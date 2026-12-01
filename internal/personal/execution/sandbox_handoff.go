package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/sandbox"
	"kagari/internal/textpage"
)

type jobHandoff struct {
	box        *stageSandbox
	producer   sandboxartifact.Job
	store      sandboxartifact.Repository
	inputs     map[string]sandboxartifact.Ref
	stop       context.CancelCauseFunc
	ready      func(context.Context, sandboxartifact.Ref) error
	candidates []sandboxartifact.Ref
}

type artifactInputArgs struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Path   string `json:"path"`
}

func (h *jobHandoff) importFile(ctx context.Context, args artifactInputArgs) (sandboxReply, error) {
	ref, ok := h.inputs[args.ID]
	if !ok || args.SHA256 != ref.SHA256 {
		return sandboxReply{Error: "artifact version is not assigned to this job"}, nil
	}
	if err := sandbox.ValidatePath(args.Path, false); err != nil {
		return sandboxToolError(err), nil
	}
	return h.box.call(ctx, func(box sandbox.Session) (sandboxReply, error) {
		source, err := h.store.OpenAssigned(ctx, h.producer, ref)
		if err != nil {
			return sandboxReply{}, err
		}
		digest := sha256.New()
		limited := &io.LimitedReader{R: source, N: ref.Size + 1}
		putErr := box.Put(ctx, args.Path, io.TeeReader(limited, digest))
		if err := errors.Join(putErr, source.Close()); err != nil {
			// Opening a bound version records its use. A failed transfer ends
			// this attempt before it can publish a result with a false dependency.
			h.stop(err)
			return sandboxReply{}, err
		}
		if limited.N != 1 || hex.EncodeToString(digest.Sum(nil)) != ref.SHA256 {
			err := errors.New("imported file differs from its assigned artifact version")
			h.stop(err)
			return sandboxReply{}, err
		}
		return sandboxReply{OK: true, Path: args.Path}, nil
	})
}

func (h *jobHandoff) exportFile(ctx context.Context, args exportAttachmentArgs) (sandboxReply, error) {
	if err := args.normalize(); err != nil {
		return sandboxToolError(err), nil
	}
	return h.box.call(ctx, func(box sandbox.Session) (sandboxReply, error) {
		ref, receipt, err := receiveExport(ctx, box, args.Path, h.box.guard, func(r io.Reader) (sandboxartifact.Ref, error) {
			return h.store.SaveCandidate(ctx, h.producer, args.Name, args.MIME, r)
		})
		if err != nil {
			return sandboxReply{}, fmt.Errorf("save candidate artifact: %w", err)
		}
		if ref.ID == "" || ref.Producer != h.producer || ref.Size != receipt.size || ref.SHA256 != receipt.digest {
			return sandboxReply{}, errors.New("candidate artifact receipt failed verification")
		}
		reply := sandboxReply{Artifact: &ref}
		if _, err := textpage.EncodeBounded(&reply, textpage.MaxBytes(ctx), nil); err != nil {
			return sandboxReply{}, err
		}
		if slices.Contains(h.candidates, ref) {
			return reply, nil
		}
		if err := h.box.guard(ctx); err != nil {
			return sandboxReply{}, err
		}
		if h.ready != nil {
			if err := h.ready(ctx, ref); err != nil {
				return sandboxReply{}, err
			}
		}
		h.candidates = append(h.candidates, ref)
		return reply, nil
	})
}
