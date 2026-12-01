// Package sandbox manages private, offline execution environments for task jobs.
package sandbox

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
)

type Backend interface {
	ImageReference() string
	Open(context.Context, string) (Session, error)
}

type Session interface {
	Run(context.Context, []string, string) (Result, error)
	Put(context.Context, string, io.Reader) error
	Get(context.Context, string, io.Writer) error
	Close(context.Context) error
}

type Result struct {
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutBytes     int64  `json:"stdout_bytes"`
	StderrBytes     int64  `json:"stderr_bytes"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
}

// ValidatePath validates slash-separated guest paths. Run accepts "." as cwd.
func ValidatePath(name string, allowDot bool) error {
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") || (name == "." && !allowDot) {
		return errors.New("expected a relative path within the sandbox workspace")
	}
	return nil
}
