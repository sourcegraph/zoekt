// Copyright 2016 Google Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gitindex

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/go-git/go-git/v5/plumbing"
)

type catfileReaderOptions struct {
	filterSpec string
	// env holds extra environment variables for git, as Options.GitEnv.
	env []string
}

// checkCatfileFilterSupport checks whether git supports filtering cat-file
// batch output. The feature was added in Git 2.50, but probing the command also
// supports vendor backports without relying on version-string parsing.
func checkCatfileFilterSupport(repoDir, filterSpec string, env []string) error {
	cmd := exec.Command("git", "cat-file", "--batch-check", "--filter="+filterSpec)
	cmd.Dir = repoDir
	cmd.Env = gitEnv(env)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if detail != "" {
			return fmt.Errorf("%w: %s", err, detail)
		}
		return err
	}
	return nil
}

// gitEnv returns the environment of a git process: this process's
// environment plus extra, as Options.GitEnv.
func gitEnv(extra []string) []string {
	return append(os.Environ(), extra...)
}

// catfileReader provides streaming access to git blob objects via a pipelined
// "git cat-file --batch --buffer" process. A writer goroutine feeds all blob
// SHAs to stdin while the caller reads responses one at a time, similar to
// archive/tar.Reader.
//
// The --buffer flag switches git's output from per-object flush (write_or_die)
// to libc stdio buffering (fwrite), reducing syscalls. After stdin EOF, git
// calls fflush(stdout) to deliver any remaining output.
//
// A closed stdout pipe is ambiguous: it can mean either clean completion or
// that git exited unsuccessfully. When a read reaches EOF, the reader waits for
// git and substitutes its exit error and stderr if it failed. Close uses the
// same wait path, since an exec.Cmd may only be waited on once.
//
// Usage:
//
//	cr, err := newCatfileReader(repoDir, ids, catfileReaderOptions{})
//	if err != nil { ... }
//	defer cr.Close()
//
//	for {
//	    size, missing, excluded, err := cr.Next()
//	    if err == io.EOF { break }
//	    if missing { continue }
//	    if excluded { continue }
//	    if size > maxSize { continue } // unread bytes auto-skipped
//	    content := make([]byte, size)
//	    io.ReadFull(cr, content)
//	}
type catfileReader struct {
	cmd    *exec.Cmd
	reader *bufio.Reader
	// ids are the requested object IDs, and next indexes the one the next
	// header must echo. The writer goroutine only reads ids.
	ids      []plumbing.Hash
	next     int
	writeErr <-chan error
	stderr   *bytes.Buffer

	// EOF handling and Close may both need to reap the process.
	waitOnce sync.Once
	waitErr  error

	// pending tracks unread content bytes + trailing LF for the current
	// entry. Next() discards any pending bytes before reading the next header.
	pending int
	// Wait closes the stdout pipe, so remember a clean EOF rather than reading
	// the closed pipe on subsequent calls to Next.
	eof bool

	closeOnce sync.Once
	closeErr  error
}

// newCatfileReader starts a "git cat-file --batch --buffer" process and feeds
// all ids to its stdin via a background goroutine. The caller must call Close
// when done. Pass a zero-value catfileReaderOptions when no options are needed.
func newCatfileReader(repoDir string, ids []plumbing.Hash, opts catfileReaderOptions) (*catfileReader, error) {
	args := []string{"cat-file", "--batch", "--buffer"}
	if opts.filterSpec != "" {
		args = append(args, "--filter="+opts.filterSpec)
	}

	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	cmd.Env = gitEnv(opts.env)
	// Stdout EOF alone does not reveal why git exited. Buffer stderr so it can
	// be attached to the process error after Wait completes.
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, fmt.Errorf("start git cat-file: %w", err)
	}

	// Writer goroutine: feed all SHAs then close stdin to trigger flush.
	writeErr := make(chan error, 1)
	go func() {
		defer close(writeErr)
		defer stdin.Close()
		bw := bufio.NewWriterSize(stdin, 64*1024)
		var hexBuf [41]byte
		hexBuf[40] = '\n'
		for _, id := range ids {
			hex.Encode(hexBuf[:40], id[:])
			if _, err := bw.Write(hexBuf[:]); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- bw.Flush()
	}()

	return &catfileReader{
		cmd:      cmd,
		reader:   bufio.NewReaderSize(stdout, 512*1024),
		ids:      ids,
		writeErr: writeErr,
		stderr:   stderr,
	}, nil
}

// Next advances to the next blob entry. It returns the blob's size and whether
// it is missing or excluded by the configured filter. Any unread content from
// the previous entry is automatically discarded. Returns io.EOF when all
// entries have been consumed.
//
// Every header must echo the next requested object ID, and every present
// object must be a blob followed by a LF. Otherwise the stream is out of sync
// with the requested IDs and Next returns an error rather than attributing
// content to the wrong file.
//
// After Next returns successfully with missing=false and excluded=false, call
// Read to consume the blob content, or call Next again to skip it.
func (cr *catfileReader) Next() (size int, missing bool, excluded bool, err error) {
	if cr.eof {
		return 0, false, false, io.EOF
	}

	// Discard unread content from the previous entry, then check its trailing
	// LF rather than discarding it blindly.
	if cr.pending > 0 {
		if cr.pending > 1 {
			if _, err := cr.reader.Discard(cr.pending - 1); err != nil {
				return 0, false, false, fmt.Errorf("discard pending bytes: %w", cr.processError(err))
			}
		}
		if err := cr.readTrailingLF(); err != nil {
			return 0, false, false, err
		}
	}

	// ReadSlice returns a view into the reader's buffer, avoiding a copy per
	// entry. It is only valid until the next read, so header must not be
	// retained past this call. Headers are far shorter than the buffer.
	headerBytes, err := cr.reader.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = cr.processError(err)
			if errors.Is(err, io.EOF) {
				cr.eof = true
			}
			return 0, false, false, err
		}
		return 0, false, false, fmt.Errorf("read header: %w", err)
	}
	header := headerBytes[:len(headerBytes)-1] // trim \n

	// Headers are "<oid> missing", "<oid> excluded" or "<oid> <type> <size>".
	firstSpace := bytes.IndexByte(header, ' ')
	if firstSpace == -1 {
		return 0, false, false, fmt.Errorf("unexpected header: %q", header)
	}
	if cr.next >= len(cr.ids) {
		return 0, false, false, fmt.Errorf("cat-file returned more entries than the %d requested: %q", len(cr.ids), header)
	}
	want := cr.ids[cr.next]
	cr.next++
	// Decode the echoed ID instead of encoding the expected one, so the check
	// stays allocation-free.
	var got plumbing.Hash
	oid := header[:firstSpace]
	if len(oid) != hex.EncodedLen(len(got)) {
		return 0, false, false, fmt.Errorf("cat-file stream out of sync: requested %s, got header %q", want, header)
	}
	if _, err := hex.Decode(got[:], oid); err != nil || got != want {
		return 0, false, false, fmt.Errorf("cat-file stream out of sync: requested %s, got header %q", want, header)
	}

	rest := header[firstSpace+1:]
	switch string(rest) {
	case "missing":
		return 0, true, false, nil
	case "excluded":
		return 0, false, true, nil
	}

	typeEnd := bytes.IndexByte(rest, ' ')
	if typeEnd == -1 {
		return 0, false, false, fmt.Errorf("unexpected header: %q", header)
	}
	if objType := rest[:typeEnd]; string(objType) != "blob" {
		return 0, false, false, fmt.Errorf("object %s has type %q, want blob", want, objType)
	}
	size, err = strconv.Atoi(string(rest[typeEnd+1:]))
	if err != nil {
		return 0, false, false, fmt.Errorf("parse size from %q: %w", header, err)
	}
	if size < 0 {
		return 0, false, false, fmt.Errorf("negative size in header %q", header)
	}

	// Track pending bytes: content + trailing LF.
	cr.pending = size + 1
	return size, false, false, nil
}

// readTrailingLF consumes the delimiter after the current entry's content and
// checks that it is a LF, which catches a size that disagrees with the stream.
func (cr *catfileReader) readTrailingLF() error {
	b, err := cr.reader.ReadByte()
	if err != nil {
		return fmt.Errorf("read trailing LF: %w", cr.processError(err))
	}
	if b != '\n' {
		return fmt.Errorf("cat-file stream out of sync: object %s not followed by LF, got %q", cr.ids[cr.next-1], b)
	}
	cr.pending = 0
	return nil
}

// Read reads from the current blob's content. Implements io.Reader. Returns
// io.EOF when the blob's content has been fully read (the trailing LF
// delimiter is consumed and checked automatically).
func (cr *catfileReader) Read(p []byte) (int, error) {
	if cr.pending <= 0 {
		return 0, io.EOF
	}

	// Don't read into the trailing LF byte — reserve it.
	contentRemaining := cr.pending - 1
	if contentRemaining <= 0 {
		// Only the trailing LF remains; consume it and signal EOF.
		if err := cr.readTrailingLF(); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}

	// Limit the read to the remaining content bytes.
	if len(p) > contentRemaining {
		p = p[:contentRemaining]
	}
	n, err := cr.reader.Read(p)
	cr.pending -= n
	if err != nil {
		return n, cr.processError(err)
	}
	// Leave the trailing LF for Next (or a further Read) to check. An error
	// returned here alongside the final bytes would be dropped by io.ReadFull.
	return n, nil
}

// Close shuts down the cat-file process and waits for it to exit.
// It is safe to call Close multiple times or concurrently.
func (cr *catfileReader) Close() error {
	cr.closeOnce.Do(func() {
		// Kill first to avoid blocking on drain when there are many
		// unconsumed entries. Gitaly uses the same kill-first pattern.
		_ = cr.cmd.Process.Kill()
		// Drain any buffered stdout so the pipe closes cleanly.
		// Must complete before cmd.Wait(), which closes the pipe.
		_, _ = io.Copy(io.Discard, cr.reader)
		// Wait for writer goroutine (unblocks via broken pipe from Kill).
		<-cr.writeErr
		err := cr.waitProcess()
		// Suppress the expected "signal: killed" error from our own Kill().
		if isKilledErr(err) {
			err = nil
		}
		cr.closeErr = err
	})
	return cr.closeErr
}

// processError turns EOF into the underlying process failure when git exited
// unsuccessfully. It only waits after EOF, when no more stdout can arrive.
func (cr *catfileReader) processError(err error) error {
	if !errors.Is(err, io.EOF) {
		return err
	}
	if processErr := cr.waitProcess(); processErr != nil {
		return processErr
	}
	return err
}

// waitProcess reaps cat-file at most once and adds its stderr to exit errors.
func (cr *catfileReader) waitProcess() error {
	cr.waitOnce.Do(func() {
		cr.waitErr = cr.cmd.Wait()
		if cr.waitErr == nil {
			return
		}
		if stderr := strings.TrimSpace(cr.stderr.String()); stderr != "" {
			cr.waitErr = fmt.Errorf("git cat-file: %w: %s", cr.waitErr, stderr)
		} else {
			cr.waitErr = fmt.Errorf("git cat-file: %w", cr.waitErr)
		}
	})
	return cr.waitErr
}

// isKilledErr reports whether err is an exec.ExitError caused by SIGKILL.
func isKilledErr(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	return ok && ws.Signal() == syscall.SIGKILL
}
