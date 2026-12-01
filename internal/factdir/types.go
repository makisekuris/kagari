// Package factdir applies authorized changes to user-managed files and journals their recovery in SQLite.
package factdir

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
)

var ErrConflict = errors.New("fact directory changed")

// A grant without a trailing slash names one file. A trailing slash grants that
// directory tree, and "." grants the whole root. Empty lists grant no access.
type Scope struct {
	Read    []string `json:"read,omitempty"`
	Create  []string `json:"create,omitempty"`
	Replace []string `json:"replace,omitempty"`
	Delete  []string `json:"delete,omitempty"`
}

func validPath(name string, directory bool) bool {
	return fs.ValidPath(name) && (directory || name != ".") && !strings.ContainsAny(name, "\x00\\")
}

func (s Scope) Validate() error {
	for _, grants := range [][]string{s.Read, s.Create, s.Replace, s.Delete} {
		for _, grant := range grants {
			if grant != "." && !validPath(strings.TrimSuffix(grant, "/"), false) {
				return fmt.Errorf("invalid fact directory grant %q", grant)
			}
		}
	}
	return nil
}

func allows(grants []string, name string, directory bool) bool {
	if !validPath(name, directory) {
		return false
	}
	for _, grant := range grants {
		if grant == "." || (strings.HasSuffix(grant, "/") && (strings.HasPrefix(name, grant) || directory && name+"/" == grant)) ||
			(!directory && name == grant) {
			return true
		}
	}
	return false
}

type Run struct {
	TaskID   int64 `json:"task_id"`
	RunID    int64 `json:"run_id"`
	Revision int64 `json:"revision"`
}

// Snapshot records SHA-256 versions under root-relative names. With Dir set,
// Pattern is a basename glob matched recursively. Without Dir, only the listed
// paths are checked. An empty version denotes a missing file.
type Snapshot struct {
	Dir     string            `json:"dir,omitempty"`
	Pattern string            `json:"pattern,omitempty"`
	Files   map[string]string `json:"files"`
}

type Edit struct {
	Path     string
	Expected string
	Artifact string // Versioned artifact reference accepted by the parent executor.
	Data     []byte
	Delete   bool
}

type Change struct {
	ID     string // Stable within the fact root, including retries of this group.
	Run    Run
	Inputs []Snapshot
	Edits  []Edit // Application order, e.g. create new name, replace index, delete old name.
}

type EditRecord struct {
	Path     string `json:"path"`
	Expected string `json:"expected"`
	Target   string `json:"target"`
	Artifact string `json:"artifact,omitempty"`
}

const (
	Applying  = "applying"
	Completed = "completed"
	Conflict  = "conflict"
)

type Result struct {
	ID      string       `json:"id"`
	Root    string       `json:"root_id"`
	Run     Run          `json:"run"`
	Status  string       `json:"status"`
	Edits   []EditRecord `json:"edits"`
	Applied []string     `json:"applied,omitempty"`
	// PreviouslyApplied paths had reached their targets before a later edit or
	// root replacement. The current observation is in Pending or Conflicts.
	PreviouslyApplied []string `json:"previously_applied,omitempty"`
	Pending           []string `json:"pending,omitempty"`
	Conflicts         []string `json:"conflicts,omitempty"`
	InputConflicts    []string `json:"input_conflicts,omitempty"`
}

type plan struct {
	Inputs []Snapshot   `json:"inputs,omitempty"`
	Edits  []EditRecord `json:"edits"`
}

func version(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func validVersion(v string) bool {
	if v == "" {
		return true
	}
	if len(v) != sha256.Size*2 || strings.ToLower(v) != v {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

func validPattern(pattern string) bool {
	if pattern == "" || strings.ContainsRune(pattern, '/') {
		return false
	}
	_, err := path.Match(pattern, "")
	return err == nil
}

func prepare(scope Scope, change Change) (plan, error) {
	if err := scope.Validate(); err != nil {
		return plan{}, err
	}
	if strings.TrimSpace(change.ID) == "" || change.Run.TaskID <= 0 || change.Run.RunID <= 0 || change.Run.Revision <= 0 || len(change.Edits) == 0 {
		return plan{}, errors.New("fact changes require an ID, task, run, revision and edits")
	}
	var p plan
	for _, input := range change.Inputs {
		if input.Dir != "" && (!allows(scope.Read, input.Dir, true) || !validPattern(input.Pattern)) || input.Dir == "" && input.Pattern != "" {
			return plan{}, errors.New("invalid or unauthorized fact input directory or pattern")
		}
		for name, old := range input.Files {
			if !allows(scope.Read, name, false) || !validVersion(old) {
				return plan{}, fmt.Errorf("invalid or unauthorized fact input %q", name)
			}
			if input.Dir != "" {
				match, _ := path.Match(input.Pattern, path.Base(name))
				if old == "" || !match || input.Dir != "." && !strings.HasPrefix(name, input.Dir+"/") {
					return plan{}, fmt.Errorf("file %q does not belong to the supplied input snapshot", name)
				}
			}
		}
		input.Files = maps.Clone(input.Files)
		p.Inputs = append(p.Inputs, input)
	}
	seen := make(map[string]bool, len(change.Edits))
	var totalBytes int64
	for _, edit := range change.Edits {
		if seen[edit.Path] || !validVersion(edit.Expected) {
			return plan{}, fmt.Errorf("duplicate edit or invalid expected version for %q", edit.Path)
		}
		seen[edit.Path] = true
		record := EditRecord{Path: edit.Path, Expected: edit.Expected, Artifact: edit.Artifact}
		grants := scope.Create
		if edit.Delete {
			if edit.Expected == "" || edit.Data != nil {
				return plan{}, fmt.Errorf("deletion of %q requires an existing version and no replacement bytes", edit.Path)
			}
			grants = scope.Delete
		} else {
			if strings.TrimSpace(edit.Artifact) == "" {
				return plan{}, fmt.Errorf("candidate for %q requires its accepted artifact reference", edit.Path)
			}
			if int64(len(edit.Data)) > MaxChangeBytes-totalBytes {
				return plan{}, fmt.Errorf("fact change candidates exceed %d bytes", MaxChangeBytes)
			}
			totalBytes += int64(len(edit.Data))
			record.Target = version(edit.Data)
			if edit.Expected != "" {
				grants = scope.Replace
			}
		}
		if !allows(grants, edit.Path, false) {
			return plan{}, fmt.Errorf("fact change to %q is outside the granted operation or path", edit.Path)
		}
		p.Edits = append(p.Edits, record)
	}
	// A file cannot also be the parent of another file in the group.
	for name := range seen {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return plan{}, fmt.Errorf("fact change %q is also a parent directory", parent)
			}
		}
	}
	return p, nil
}

func sortedUnique(paths []string) []string {
	slices.Sort(paths)
	return slices.Compact(paths)
}
