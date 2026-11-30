package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/abmantis/agent-elevator/internal/proto"
)

// pending is a request waiting for its code. The command stored here is the
// one that runs: exec only carries the id and code.
type pending struct {
	id       string
	code     string
	argv     []string
	cwd      string
	reason   string
	peer     peer
	warnings []string
	created  time.Time
	expires  time.Time
	attempts int
	timer    *time.Timer
	// ctx is done once the request is no longer pending or the daemon stops.
	ctx  context.Context
	stop context.CancelFunc
}

func (s *Server) add(ctx context.Context, req proto.Request, pr peer) *pending {
	now := time.Now()
	p := &pending{
		code:     randomCode(),
		argv:     req.Argv,
		cwd:      req.Cwd,
		reason:   req.Reason,
		peer:     pr,
		warnings: warnings(req.Argv, req.Cwd, pr.Cwd),
		created:  now,
		expires:  now.Add(s.cfg.CodeTTL),
	}
	p.ctx, p.stop = context.WithCancel(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		p.id = randomID()
		if _, taken := s.reqs[p.id]; !taken {
			break
		}
	}
	s.reqs[p.id] = p
	id := p.id
	p.timer = time.AfterFunc(s.cfg.CodeTTL, func() { s.expire(id) })
	return p
}

// drop removes p from the pending requests. s.mu must be held.
func (s *Server) drop(p *pending) {
	delete(s.reqs, p.id)
	p.timer.Stop()
	p.stop()
}

func (s *Server) expire(id string) {
	s.mu.Lock()
	p, ok := s.reqs[id]
	if ok {
		s.drop(p)
	}
	s.mu.Unlock()
	if ok {
		s.ui.finished(id, outcomeDropped, "expired")
	}
}

// cancel drops a pending request. It needs no code: it can only reduce what runs.
func (s *Server) cancel(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.reqs[id]
	if ok {
		s.drop(p)
	}
	return ok
}

// redeem removes and returns the request if code matches. Wrong codes count
// against the request and against the daemon-wide failure budget.
func (s *Server) redeem(id, code string) (*pending, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.failures >= s.cfg.MaxFailures {
		s.ui.event(id, "exec refused: exec is disabled")
		return nil, errors.New("exec is disabled after too many wrong codes; the user must restart the daemon")
	}
	p, ok := s.reqs[id]
	if !ok {
		s.ui.event(id, "exec refused: unknown or expired request")
		return nil, errors.New("unknown or expired request")
	}

	if subtle.ConstantTimeCompare([]byte(code), []byte(p.code)) == 1 {
		s.drop(p)
		return p, nil
	}

	p.attempts++
	s.failures++
	msg := fmt.Sprintf("wrong code (attempt %d of %d)", p.attempts, s.cfg.MaxAttempts)
	if p.attempts >= s.cfg.MaxAttempts {
		s.drop(p)
		msg += ", request revoked"
		s.ui.finished(id, outcomeDropped, "%s", msg)
	} else {
		s.ui.event(id, "%s", msg)
	}
	if s.failures >= s.cfg.MaxFailures {
		s.ui.alert("%d wrong codes in total: exec is disabled until the daemon is restarted", s.failures)
	}
	return nil, errors.New(msg)
}

func randomCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(10000))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%04d", n.Int64())
}

// validID reports whether id has the form randomID makes.
func validID(id string) bool {
	if len(id) != 8 {
		return false
	}
	for _, c := range []byte(id) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func randomID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}
