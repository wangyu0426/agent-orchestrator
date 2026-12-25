package scmpoller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
)

// ErrSourceInUse is returned by Listen when a live poller already answers on
// the socket, so two sources can never serve the same path.
var ErrSourceInUse = errors.New("scmpoller: another source is already serving this socket")

// Listen binds the private job socket. The parent directory is created 0700
// and the socket is 0600. A socket file that nobody answers is stale and is
// replaced; one that answers is a live source and is never displaced.
func Listen(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := checkPrivateDir(dir); err != nil {
		return nil, err
	}
	unlock, err := lockSocketDir(path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = c.Close()
		return nil, fmt.Errorf("%w: %s", ErrSourceInUse, path)
	}
	switch fi, err := os.Lstat(path); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.Mode().Type() != os.ModeSocket:
		return nil, fmt.Errorf("scmpoller: %s exists and is not a socket", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// Server answers jobs from the daemon with Exec. It accepts one job per
// connection, only from AllowUID, and never more than MaxConns at once.
type Server struct {
	Exec     scmjobs.Executor
	AllowUID uint32
	// MaxConns caps concurrent jobs; excess connections are closed unanswered.
	// Zero means 8.
	MaxConns int
	// JobTimeout bounds one job, including reading the request; zero means 60s.
	JobTimeout time.Duration
}

// Serve accepts connections until ln is closed.
func (s *Server) Serve(ln net.Listener) error {
	limit := s.MaxConns
	if limit <= 0 {
		limit = 8
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s.handle(conn)
		}()
	}
}

func (s *Server) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	timeout := s.JobTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if uid, err := peerUID(conn); err != nil || uid != s.AllowUID {
		return // never answer an unverified peer
	}
	var req request
	if err := readFrame(conn, &req); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = writeFrame(conn, s.answer(ctx, req.Job))
}

func (s *Server) answer(ctx context.Context, job scmjobs.Job) (resp response) {
	defer func() {
		if r := recover(); r != nil {
			resp = response{Reject: fmt.Sprint("poller panic: ", r), RejectCode: "internal"}
		}
	}()
	res, err := s.Exec.Execute(ctx, job)
	if err != nil {
		return response{Reject: err.Error(), RejectCode: rejectCode(err)}
	}
	return response{Result: encodeResult(res)}
}

var rejectSentinels = map[string]error{
	"invalid_job":        scmjobs.ErrInvalidJob,
	"unknown_operation":  scmjobs.ErrUnknownOperation,
	"unknown_source":     scmjobs.ErrUnknownSource,
	"cross_repo":         scmjobs.ErrCrossRepo,
	"invalid_page_token": scmjobs.ErrInvalidPageToken,
	"result_mismatch":    scmjobs.ErrResultMismatch,
}

func rejectCode(err error) string {
	for code, s := range rejectSentinels {
		if errors.Is(err, s) {
			return code
		}
	}
	return "internal"
}
