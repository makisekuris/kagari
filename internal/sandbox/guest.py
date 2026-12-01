"""Runs inside the pinned Linux guest. User commands never run as the transfer user."""
import base64
import ctypes
import hashlib
import json
import os
import resource
import secrets
import selectors
import stat
import subprocess
import sys

WORK = "/workspace"
CONTROL = "/kagari-control"
WORKER = 65534
DIR_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW


def drop_privileges():
    os.setgroups([])
    os.setgid(WORKER)
    os.setuid(WORKER)
    # Linux PR_SET_NO_NEW_PRIVS prevents setuid programs from raising the
    # worker's privileges after exec, including bypassing RLIMIT_NPROC.
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.prctl(38, 1, 0, 0, 0) != 0:
        err = ctypes.get_errno()
        raise OSError(err, os.strerror(err))
    os.environ["HOME"] = WORK
    os.umask(0o077)


def directory(parts, create=False):
    fd = os.open(WORK, DIR_FLAGS)
    try:
        for part in parts:
            if part in ("", ".", "..") or "/" in part:
                raise ValueError("invalid workspace path component")
            if create:
                try:
                    os.mkdir(part, 0o700, dir_fd=fd)
                except FileExistsError:
                    pass
            child = os.open(part, DIR_FLAGS, dir_fd=fd)
            os.close(fd)
            fd = child
        return fd
    except BaseException:
        os.close(fd)
        raise


def regular(info):
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        raise ValueError("expected a regular file with a single link")


def transfer(source, dest, limit):
    size = 0
    digest = hashlib.sha256()
    while True:
        chunk = source.read(min(65536, limit + 1 - size))
        if not chunk:
            break
        size += len(chunk)
        if size > limit:
            raise ValueError("file exceeds the transfer byte limit")
        dest.write(chunk)
        digest.update(chunk)
    return {"size": size, "digest": digest.hexdigest()}


def get_file(req):
    # The REST copy endpoint only ever reads this root-owned snapshot. An
    # unprivileged background process can neither replace it nor grow it.
    with open(CONTROL + "/output", "wb") as output:
        drop_privileges()
        parts = req["path"].split("/")
        parent = directory(parts[:-1])
        fd = os.open(parts[-1], os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=parent)
        with os.fdopen(fd, "rb") as source:
            info = os.fstat(fd)
            regular(info)
            if info.st_size > req["limit"]:
                raise ValueError("file exceeds the transfer byte limit")
            receipt = transfer(source, output, req["limit"])
            after = os.fstat(fd)
            if (receipt["size"] != info.st_size or after.st_size != info.st_size or
                    after.st_mtime_ns != info.st_mtime_ns or after.st_ctime_ns != info.st_ctime_ns):
                raise ValueError("file changed while exporting")
            return receipt


def put_file(req):
    with open(CONTROL + "/input", "rb") as source:
        drop_privileges()
        parts = req["path"].split("/")
        parent = directory(parts[:-1], create=True)
        name = parts[-1]
        try:
            regular(os.stat(name, dir_fd=parent, follow_symlinks=False))
        except FileNotFoundError:
            pass
        temp = ".kagari-" + secrets.token_hex(16)
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=parent)
        try:
            with os.fdopen(fd, "wb") as dest:
                receipt = transfer(source, dest, req["limit"])
            if receipt["size"] != req["size"] or receipt["digest"] != req["digest"]:
                raise ValueError("incomplete sandbox upload")
            os.replace(temp, name, src_dir_fd=parent, dst_dir_fd=parent)
            return receipt
        finally:
            try:
                os.unlink(temp, dir_fd=parent)
            except FileNotFoundError:
                pass


def run(req):
    drop_privileges()
    resource.setrlimit(resource.RLIMIT_NPROC, (req["processes"], req["processes"]))
    cwd = directory([] if req["cwd"] == "." else req["cwd"].split("/"))
    os.fchdir(cwd)
    os.close(cwd)
    proc = subprocess.Popen(req["argv"], stdin=subprocess.DEVNULL,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    cap = req["output"]
    buffers = {"stdout": bytearray(), "stderr": bytearray()}
    counts = {"stdout": 0, "stderr": 0}
    with selectors.DefaultSelector() as sel:
        for name in buffers:
            sel.register(getattr(proc, name), selectors.EVENT_READ, name)
        while sel.get_map():
            for key, _ in sel.select():
                chunk = os.read(key.fd, 65536)
                if not chunk:
                    sel.unregister(key.fd)
                    key.fileobj.close()
                    continue
                name = key.data
                counts[name] += len(chunk)
                remaining = cap - len(buffers[name])
                buffers[name].extend(chunk[:remaining])
    code = proc.wait()
    result = {"exit_code": code if code >= 0 else 128 - code}
    for name in buffers:
        result[name] = base64.b64encode(buffers[name]).decode("ascii")
        result[name + "_bytes"] = counts[name]
    return result


def main():
    op = sys.argv[1]
    req = json.loads(sys.stdin.buffer.readline())
    if op == "init":
        interpreter = os.path.realpath(sys.executable)
        component = interpreter
        while True:
            info = os.stat(component)
            if info.st_uid != 0 or info.st_mode & 0o022:
                raise ValueError("guest interpreter path must be owned and writable only by root")
            if component == "/":
                break
            component = os.path.dirname(component)
        os.mkdir(CONTROL, 0o700)
        os.makedirs(WORK, exist_ok=True)
        fd = os.open(WORK, DIR_FLAGS)
        if os.listdir(fd):
            raise ValueError("sandbox workspace must start empty")
        os.fchmod(fd, 0o700)
        os.fchown(fd, WORKER, WORKER)
        drop_privileges()
        # BoxLite uses max(requested disk, base image size). A larger image
        # must fail admission instead of silently raising the job's quota.
        fs = os.fstatvfs(fd)
        with open("/proc/meminfo") as memory:
            memory_kib = int(next(line for line in memory if line.startswith("MemTotal:")).split()[1])
        if (os.cpu_count() > req["cpus"] or memory_kib > req["memory"] * 1024 or
                fs.f_frsize * fs.f_blocks > req["disk"] * 1024 ** 3):
            raise ValueError("guest CPU, memory or filesystem exceeds the configured limit")
        return {"interpreter": interpreter}
    if op == "run":
        return run(req)
    if op == "get":
        return get_file(req)
    if op == "put":
        return put_file(req)
    raise ValueError("unknown sandbox operation")


try:
    print(json.dumps(main(), separators=(",", ":")))
except (OSError, ValueError, subprocess.SubprocessError) as exc:
    print(str(exc), file=sys.stderr)
    sys.exit(1)
