package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/sandbox"
	"kagari/internal/textpage"
)

type importAttachmentArgs struct {
	ID   string `json:"id"`
	Path string `json:"path,omitempty"`
}

func (j *stageSandbox) importAttachment(files channel.Files, allowed map[string]bool) func(context.Context, importAttachmentArgs) (sandboxReply, error) {
	return func(ctx context.Context, args importAttachmentArgs) (sandboxReply, error) {
		if err := j.guard(ctx); err != nil {
			return sandboxReply{}, err
		}
		if !allowed[args.ID] {
			return sandboxReply{Error: "attachment is not part of this task"}, nil
		}
		file, err := files.Attachment(ctx, args.ID)
		if err != nil {
			return sandboxToolError(err), nil
		}
		if file.Deleted || file.Error != "" || file.Size < 0 || file.Size > channel.MaxFileBytes {
			return sandboxToolError(personal.ErrAttachmentUnavailable), nil
		}
		if args.Path == "" {
			args.Path = file.Name
		}
		if err := sandbox.ValidatePath(args.Path, false); err != nil {
			return sandboxToolError(err), nil
		}
		return j.call(ctx, func(box sandbox.Session) (sandboxReply, error) {
			source, err := files.OpenAttachment(ctx, args.ID)
			if err != nil {
				return sandboxReply{}, err
			}
			data := &io.LimitedReader{R: source, N: file.Size + 1}
			putErr := box.Put(ctx, args.Path, data)
			if err := errors.Join(putErr, source.Close()); err != nil {
				return sandboxReply{}, err
			}
			if data.N != 1 {
				return sandboxReply{}, errors.New("imported attachment size differs from its stored size")
			}
			return sandboxReply{OK: true, Path: args.Path}, nil
		})
	}
}

type exportAttachmentArgs struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
	MIME string `json:"mime,omitempty"`
}

func (args *exportAttachmentArgs) normalize() error {
	if err := sandbox.ValidatePath(args.Path, false); err != nil {
		return err
	}
	if args.Name == "" {
		args.Name = path.Base(args.Path)
	}
	args.Name = personal.SafeAttachmentName(args.Name)
	if args.Name == "" {
		return errors.New("a filename is required")
	}
	if args.MIME != "" {
		mediaType, _, err := mime.ParseMediaType(args.MIME)
		if err != nil {
			return err
		}
		args.MIME = mediaType
	}
	return nil
}

func (j *stageSandbox) exportAttachment(files channel.Files, allowed map[string]bool, register func(channel.Attachment)) func(context.Context, exportAttachmentArgs) (sandboxReply, error) {
	return func(ctx context.Context, args exportAttachmentArgs) (sandboxReply, error) {
		if err := args.normalize(); err != nil {
			return sandboxToolError(err), nil
		}
		return j.call(ctx, func(box sandbox.Session) (sandboxReply, error) {
			reply, err := j.saveExport(ctx, box, files, args)
			if err != nil {
				return sandboxReply{}, err
			}
			file := *reply.Attachment
			j.exports = append(j.exports, file.ID)
			allowed[file.ID] = true
			register(file)
			return reply, nil
		})
	}
}

type exportReceipt struct {
	size   int64
	digest string
}

func receiveExport[T any](ctx context.Context, box sandbox.Session, path string, guard func(context.Context) error, save func(io.Reader) (T, error)) (T, exportReceipt, error) {
	exportCtx, cancel := context.WithCancel(ctx)
	reader, writer := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		err := box.Get(exportCtx, path, writer)
		if err == nil {
			err = guard(ctx)
		}
		// The recipient may publish only after a clean EOF from the exporter.
		_ = writer.CloseWithError(err)
		finished <- err
	}()
	digest := sha256.New()
	limited := &io.LimitedReader{R: reader, N: channel.MaxFileBytes + 1}
	file, saveErr := save(io.TeeReader(limited, digest))
	// A full store or the size limit can stop the reader while Get is still writing.
	_ = reader.CloseWithError(saveErr)
	cancel()
	exportErr := <-finished
	if saveErr != nil {
		return file, exportReceipt{}, saveErr
	}
	receipt := exportReceipt{size: channel.MaxFileBytes + 1 - limited.N, digest: hex.EncodeToString(digest.Sum(nil))}
	if exportErr == nil && receipt.size > channel.MaxFileBytes {
		exportErr = fmt.Errorf("export exceeds %d bytes", channel.MaxFileBytes)
	}
	return file, receipt, exportErr
}

func (j *stageSandbox) saveExport(ctx context.Context, box sandbox.Session, files channel.Files, args exportAttachmentArgs) (sandboxReply, error) {
	file, receipt, exportErr := receiveExport(ctx, box, args.Path, j.guard, func(r io.Reader) (channel.Attachment, error) {
		return files.SaveAttachment(ctx, args.Name, args.MIME, r)
	})
	if exportErr != nil && file.ID == "" {
		return sandboxReply{}, fmt.Errorf("save exported attachment: %w", exportErr)
	}
	reply := sandboxReply{Attachment: &file, SHA256: receipt.digest}
	if exportErr == nil && receipt.size != file.Size {
		exportErr = errors.New("exported attachment failed its size check")
	}
	if exportErr == nil {
		_, exportErr = textpage.EncodeBounded(&reply, textpage.MaxBytes(ctx), nil)
	}
	if exportErr == nil {
		exportErr = j.guard(ctx)
	}
	if exportErr != nil {
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		return sandboxReply{}, errors.Join(exportErr, j.discard(cleanupCtx, file.ID))
	}
	return reply, nil
}
