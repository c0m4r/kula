package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Report formats -format accepts.
const (
	formatText  = "text"
	formatJSON  = "json"
	formatJUnit = "junit"
	formatSARIF = "sarif"
)

var reportFormats = []string{formatText, formatJSON, formatJUnit, formatSARIF}

// resolveFormat returns the report format -format and -json ask for. An
// empty -format means text; -json means -format json and conflicts with any
// other -format.
func resolveFormat(format string, asJSON bool) (string, error) {
	name := strings.ToLower(strings.TrimSpace(format))
	if name != "" && !slices.Contains(reportFormats, name) {
		return "", fmt.Errorf("invalid -format %q (want %s)", format, strings.Join(reportFormats, "|"))
	}
	switch {
	case asJSON && name != "" && name != formatJSON:
		return "", fmt.Errorf("-json means -format json; it conflicts with -format %q", format)
	case asJSON:
		return formatJSON, nil
	case name == "":
		return formatText, nil
	default:
		return name, nil
	}
}

// writeFormat writes the report to w in format. The text report closes with
// what gates the exit status, the failing safeguards and the -expect keys not
// met, and is colored unless noColor is set.
func (r *Report) writeFormat(w io.Writer, format string, failOn Severity, noColor bool) error {
	switch format {
	case formatJSON:
		return r.writeJSON(w)
	case formatJUnit:
		return r.writeJUnit(w, failOn)
	case formatSARIF:
		return r.writeSARIF(w, failOn)
	default:
		ew := &errWriter{w: w}
		r.writeText(ew, noColor)
		var gating []string
		if ids := r.failingIDs(failOn); len(ids) > 0 {
			gating = append(gating, fmt.Sprintf("FAILING safeguards at/above %s: %s", failOn, strings.Join(ids, ", ")))
		}
		// A FAIL against -expect gates below -fail-on too.
		if unmet := r.unmetExpectations(); len(unmet) > 0 {
			gating = append(gating, "EXPECTED posture not met: "+strings.Join(unmet, ", "))
		}
		if len(gating) > 0 {
			_, _ = fmt.Fprintf(ew, "\n%s\n", strings.Join(gating, "\n"))
		}
		return ew.err
	}
}

// errWriter keeps the first error a write returns, for code that does not
// check each write.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	e.err = err
	return n, err
}

// createReportFile creates or truncates the -o file. The scan opens it before
// it starts, so a path that cannot be written fails at once instead of after
// the scan. A new file is readable by its owner alone, as the report maps the
// target's weak spots; an existing one keeps its mode. A symbolic link to a
// file is refused: another user who can write to the directory may have put it
// there, to have the report replace a file of the operator's. One that leads
// to a device or a pipe loses nothing, and a link that stands for one of the
// scanner's own descriptors is the operator's redirection.
func createReportFile(path string) (*os.File, error) {
	if ownDescriptor(path) {
		return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	}
	// O_EXCL creates nothing through a link.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if !errors.Is(err, fs.ErrExist) {
		return file, err
	}
	// Opened before it is looked at, and emptied only after, so that nothing
	// put in its place in between is.
	link := &fs.PathError{Op: "open", Path: path, Err: errors.New("a symbolic link to a file: name the file itself")}
	file, err = os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, link
	}
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err == nil && opened.Mode().IsRegular() {
		var named fs.FileInfo
		if named, err = os.Lstat(path); err == nil && !os.SameFile(opened, named) {
			err = link
		}
		if err == nil {
			err = file.Truncate(0)
		}
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// ownDescriptor reports whether path names a descriptor of the scanner's own,
// as -o /dev/stderr and -o /dev/fd/3 do.
func ownDescriptor(path string) bool {
	switch path = filepath.Clean(path); filepath.Dir(path) {
	case "/dev":
		return path == "/dev/stdout" || path == "/dev/stderr"
	case "/dev/fd", "/proc/self/fd":
		return true
	}
	return false
}

// writeReportFile writes the report to the -o file in format, never colored,
// and closes it.
func writeReportFile(file *os.File, r *Report, format string, failOn Severity) error {
	err := r.writeFormat(file, format, failOn, true)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}
