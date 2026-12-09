package gitutil

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

var (
	ErrObjectNotFound   = errors.New("git object not found")
	ErrNotBlob          = errors.New("git object is not a blob")
	ErrBlobReaderClosed = errors.New("git blob reader closed")
)

func validOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	_, err := hex.DecodeString(oid)
	return err == nil
}

// BlobReader serializes requests over one cat-file --batch process. Read and
// ReadTo consume exact byte counts, not text lines. A canceled in-flight read
// or a broken protocol closes the reader; create another reader to continue.
// Cancellation while waiting for another read does not affect that read.
type BlobReader struct {
	ctx            context.Context
	cmd            *exec.Cmd
	in             io.WriteCloser
	out            *bufio.Reader
	gate           chan struct{}
	closed, exited chan struct{}
	once           sync.Once
}

func NewBlobReader(ctx context.Context, repoPath string) (*BlobReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--no-replace-objects", "cat-file", "--batch")
	cmd.Dir = repoPath
	cmd.Stderr = io.Discard
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, fmt.Errorf("start git cat-file: %w", err)
	}
	r := &BlobReader{ctx: ctx, cmd: cmd, in: in, out: bufio.NewReader(out), gate: make(chan struct{}, 1), closed: make(chan struct{}), exited: make(chan struct{})}
	r.gate <- struct{}{}
	go func() { _ = cmd.Wait(); close(r.exited) }()
	return r, nil
}
func (r *BlobReader) abort() {
	r.once.Do(func() { close(r.closed); _ = r.in.Close(); _ = r.cmd.Process.Kill() })
}

// Close interrupts active I/O and reaps the process. It is idempotent and does
// not wait for a caller to finish a blocked ReadTo before interrupting it.
func (r *BlobReader) Close() error { r.abort(); <-r.exited; return nil }
func (r *BlobReader) Read(ctx context.Context, oid string) ([]byte, error) {
	var b bytes.Buffer
	if _, err := r.ReadTo(ctx, oid, &b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// ReadTo streams even large blobs without buffering their full contents. An
// output writer error poisons the stream, because its frame is incomplete.
func (r *BlobReader) ReadTo(ctx context.Context, oid string, w io.Writer) (n int64, readErr error) {
	if !validOID(oid) {
		return 0, errors.New("blob read requires a full hexadecimal object ID")
	}
	if w == nil {
		return 0, errors.New("blob read requires an output writer")
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-r.closed:
		return 0, ErrBlobReaderClosed
	case <-r.gate:
	}
	defer func() { r.gate <- struct{}{} }()
	select {
	case <-r.closed:
		return 0, ErrBlobReaderClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, r.abort)
	defer stop()
	defer func() {
		if ctx.Err() != nil {
			readErr = ctx.Err()
		} else if r.ctx.Err() != nil {
			readErr = r.ctx.Err()
		}
	}()
	fail := func(err error) (int64, error) { r.abort(); return n, fmt.Errorf("git cat-file stream: %w", err) }
	request := oid + "\n"
	if written, err := io.WriteString(r.in, request); err != nil {
		return fail(err)
	} else if written != len(request) {
		return fail(io.ErrShortWrite)
	}
	header, err := r.out.ReadSlice('\n')
	if err != nil {
		return fail(err)
	}
	fields := strings.Fields(string(header))
	if len(fields) == 2 && fields[1] == "missing" && strings.EqualFold(fields[0], oid) {
		return 0, ErrObjectNotFound
	}
	if len(fields) != 3 || !strings.EqualFold(fields[0], oid) {
		return fail(errors.New("invalid object header"))
	}
	switch fields[1] {
	case "blob", "tree", "commit", "tag":
	default:
		return fail(errors.New("invalid object type"))
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return fail(errors.New("invalid object size"))
	}
	dest := w
	if fields[1] != "blob" {
		dest = io.Discard
	}
	n, err = io.CopyN(dest, r.out, size)
	if err != nil {
		return fail(err)
	}
	end, err := r.out.ReadByte()
	if err != nil {
		return fail(err)
	}
	if end != '\n' {
		return fail(errors.New("missing object terminator"))
	}
	if fields[1] != "blob" {
		return 0, ErrNotBlob
	}
	return n, nil
}
