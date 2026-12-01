package sandbox

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"kagari/internal/channel"
)

type receipt struct {
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

// Unlink immediately so that SIGKILL cannot leave task bytes in the runtime home.
func transferFile(home string) (*os.File, error) {
	f, err := os.CreateTemp(home, ".transfer-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type ctxReader struct {
	ctx   context.Context
	input io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.input.Read(p)
}

func interruptStream(ctx context.Context, stream any) func() bool {
	return context.AfterFunc(ctx, func() {
		switch stream := stream.(type) {
		case interface{ CloseWithError(error) error }:
			_ = stream.CloseWithError(ctx.Err())
		case io.Closer:
			_ = stream.Close()
		}
	})
}

func (s *boxSession) Put(ctx context.Context, path string, src io.Reader) error {
	if err := ValidatePath(path, false); err != nil {
		return err
	}
	return s.operation(ctx, func(ctx context.Context) error {
		stop := interruptStream(ctx, src)
		defer stop()
		file, err := transferFile(s.opts.Home)
		if err != nil {
			return err
		}
		defer file.Close()
		hash := sha256.New()
		n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(ctxReader{ctx, src}, channel.MaxFileBytes+1))
		if err != nil {
			return err
		}
		if n > channel.MaxFileBytes {
			return fmt.Errorf("sandbox file exceeds %d bytes", channel.MaxFileBytes)
		}
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := s.upload(ctx, file, n); err != nil {
			return err
		}
		sent := receipt{Size: n, Digest: hex.EncodeToString(hash.Sum(nil))}
		data, err := s.helper(ctx, "put", map[string]any{"path": path, "limit": channel.MaxFileBytes, "size": sent.Size, "digest": sent.Digest})
		if err != nil {
			return err
		}
		var got receipt
		if err := json.Unmarshal(data, &got); err != nil {
			return err
		}
		if got != sent {
			return errors.New("sandbox upload receipt does not match the input")
		}
		return nil
	})
}

func (s *boxSession) upload(ctx context.Context, file *os.File, size int64) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		tw := tar.NewWriter(w)
		err := tw.WriteHeader(&tar.Header{Name: "input", Mode: 0600, Size: size, Typeflag: tar.TypeReg})
		if err == nil {
			_, err = io.Copy(tw, file)
		}
		if err == nil {
			err = tw.Close()
		}
		_ = w.CloseWithError(err)
		done <- err
	}()
	resp, err := s.server.request(ctx, http.MethodPut, "/v1/boxes/"+url.PathEscape(s.target)+"/files?path=/kagari-control/input", "application/x-tar", r)
	r.Close()
	writeErr := <-done
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return responseError(resp)
	}
	return writeErr
}

func (s *boxSession) Get(ctx context.Context, path string, dst io.Writer) error {
	if err := ValidatePath(path, false); err != nil {
		return err
	}
	return s.operation(ctx, func(ctx context.Context) error {
		data, err := s.helper(ctx, "get", map[string]any{"path": path, "limit": channel.MaxFileBytes})
		if err != nil {
			return err
		}
		var expected receipt
		if err := json.Unmarshal(data, &expected); err != nil {
			return err
		}
		if expected.Size < 0 || expected.Size > channel.MaxFileBytes || len(expected.Digest) != sha256.Size*2 {
			return errors.New("invalid sandbox export receipt")
		}
		resp, err := s.server.request(ctx, http.MethodGet, "/v1/boxes/"+url.PathEscape(s.target)+"/files?path=/kagari-control/output", "", nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return responseError(resp)
		}
		file, err := transferFile(s.opts.Home)
		if err != nil {
			return err
		}
		defer file.Close()
		if err := readExport(resp.Body, file, expected); err != nil {
			return err
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		stop := interruptStream(ctx, dst)
		defer stop()
		_, err = io.Copy(dst, ctxReader{ctx, file})
		return err
	})
}

// The download is a tar stream even for a single file. Never extract its paths
// onto the host. Only the verified bytes of the selected snapshot reach dst.
func readExport(input io.Reader, file io.Writer, expected receipt) error {
	limited := &io.LimitedReader{R: input, N: expected.Size + 64*1024}
	tr := tar.NewReader(limited)
	h, err := tr.Next()
	if err != nil {
		return err
	}
	if h.Name != "output" || h.Typeflag != tar.TypeReg || h.Size != expected.Size {
		return errors.New("sandbox export must contain the selected regular file")
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), tr)
	if err != nil {
		return err
	}
	if n != expected.Size || hex.EncodeToString(hash.Sum(nil)) != expected.Digest {
		return errors.New("sandbox export size or digest mismatch")
	}
	before := limited.N
	if _, err := tr.Next(); err != io.EOF {
		return errors.New("unexpected sandbox export archive entry")
	}
	padding := (512 - n%512) % 512
	if before-limited.N < padding+1024 {
		return errors.New("incomplete sandbox export archive")
	}
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return err
	}
	if limited.N == 0 {
		return errors.New("oversized sandbox export archive")
	}
	return nil
}
