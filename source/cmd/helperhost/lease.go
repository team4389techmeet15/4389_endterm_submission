//go:build darwin

package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// supervisorAPI is what the lease asks of the service supervisor.
type supervisorAPI interface {
	apply(applyRequest) error
	restart(service string) error
	snapshot() []serviceStatus
	stopAll()
}

// replyTimeout bounds each reply on the lease. An app that stops reading
// for this long loses the lease.
const replyTimeout = 10 * time.Second

// leaseServer serves the app over the lease socket.
//
// Each connection's peer is checked on its own goroutine, so a slow check
// cannot hold back another. The first connection whose peer verifies is the
// lease, and it is the only connection the host ever serves. A connection
// whose peer does not verify gets "forbidden", a verified one after the
// first gets "busy", and both are closed unread.
//
// On the lease, the host first sends a hello line with a fresh nonce. Before
// it acts on each request, it checks the peer again and requires the token
// of its first check, and the request must carry the nonce. The first
// request must be "lease". When the lease connection closes, or any of
// these checks fails, the host stops every service and exits. A host that
// no verified connection takes within claimWait also stops and exits.
type leaseServer struct {
	verify    func(*net.UnixConn) (peerToken, error)
	sup       supervisorAPI
	exit      func(int)
	claimWait time.Duration
	browser   browserLauncher

	mu sync.Mutex
	// taken is set by the first verified connection, or when the claim
	// window ends without one, and never cleared.
	taken bool
	// closed is set when serve returns, so no connection takes the lease after.
	closed bool
	// lease is the live lease connection, or nil.
	lease net.Conn
}

// serve accepts connections on ln until ln closes. Before it returns, it
// closes a live lease and waits for every connection to finish.
func (s *leaseServer) serve(ln net.Listener) {
	claim := time.AfterFunc(s.claimWait, s.endClaim)
	defer claim.Stop()
	var wg sync.WaitGroup
	defer func() {
		s.mu.Lock()
		s.closed = true
		if s.lease != nil {
			s.lease.Close()
		}
		s.mu.Unlock()
		wg.Wait()
	}()
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			log.Printf("accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handle(conn)
		}()
	}
}

// handle checks a new connection's peer and serves it as the lease, or turns
// it away.
func (s *leaseServer) handle(conn net.Conn) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		turnAway(conn, codeForbidden)
		return
	}
	tok, err := s.verify(uc)
	if err != nil {
		log.Printf("refused a peer: %v", err)
		turnAway(uc, codeForbidden)
		return
	}
	if !s.take(uc) {
		log.Printf("refused a verified peer: the host serves one lease")
		turnAway(uc, codeBusy)
		return
	}
	s.serveLease(uc, tok)
}

// endClaim stops every service and exits when no connection has taken the
// lease. A later connection gets "busy" until the host exits.
func (s *leaseServer) endClaim() {
	s.mu.Lock()
	if s.taken || s.closed {
		s.mu.Unlock()
		return
	}
	s.taken = true
	s.mu.Unlock()
	log.Printf("no lease within %v: stopping every service", s.claimWait)
	s.sup.stopAll()
	s.exit(0)
}

func (s *leaseServer) take(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken || s.closed {
		return false
	}
	s.taken, s.lease = true, c
	return true
}

func (s *leaseServer) serveLease(c *net.UnixConn, tok peerToken) {
	log.Printf("lease connection open")
	why := s.answerAll(c, tok, newNonce())
	c.Close()
	s.mu.Lock()
	s.lease = nil
	s.mu.Unlock()
	log.Printf("lease closed (%s): stopping every service", why)
	s.sup.stopAll()
	s.exit(0)
}

// newNonce returns 16 random bytes in lowercase hex.
func newNonce() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// answerAll sends the hello, then answers requests on the lease until it
// ends, and says why it ended. tok is the peer token of the first check.
func (s *leaseServer) answerAll(c *net.UnixConn, tok peerToken, nonce string) string {
	if err := reply(c, response{OK: true, Nonce: nonce}); err != nil {
		return "hello: " + err.Error()
	}
	r := bufio.NewReader(c)
	leased := false
	for {
		req, err := readRequest(r)
		var refused *refusal
		isRefusal := errors.As(err, &refused)
		if err != nil && !isRefusal {
			if errors.Is(err, errLineTooLong) {
				_ = reply(c, response{Code: codeBadRequest})
			}
			return err.Error()
		}
		// The token names whichever process used the socket last, so the
		// peer is checked again now, and must be the process of the first
		// check.
		now, err := s.verify(c)
		if err != nil {
			return "the peer failed its check: " + err.Error()
		}
		if now != tok {
			return "the peer is no longer the process that took the lease"
		}
		if subtle.ConstantTimeCompare([]byte(req.Nonce), []byte(nonce)) != 1 {
			return "a request without the lease nonce"
		}
		var resp response
		if isRefusal {
			log.Printf("refused request %d: %v", req.ID, refused)
			resp = response{ID: req.ID, Code: refused.code}
		} else {
			resp = s.answer(req, &leased)
		}
		if err := reply(c, resp); err != nil {
			return "reply: " + err.Error()
		}
	}
}

func (s *leaseServer) answer(req request, leased *bool) response {
	var err error
	switch {
	case !*leased && req.Op != opLease:
		err = refuse(codeBadRequest, "the first request must be lease")
	case !*leased:
		*leased = true
		log.Printf("lease taken")
	case req.Op == opLease:
		err = refuse(codeBadRequest, "the lease is already held")
	case req.Op == opStatus:
		return response{ID: req.ID, OK: true, Services: s.sup.snapshot()}
	case req.Op == opApply:
		err = s.sup.apply(*req.Apply)
	case req.Op == opRestart:
		err = s.sup.restart(req.Service)
	case req.Op == opOpenBrowser:
		err = s.browser.open(*req.Browser)
	}
	if err != nil {
		log.Printf("refused request %d (%s): %s", req.ID, req.Op, describe(err))
		return response{ID: req.ID, Code: refusalCode(err)}
	}
	return response{ID: req.ID, OK: true}
}

// describe is the text of a refusal, which never quotes a request value, and
// only the response code of any other error.
func describe(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return err.Error()
	}
	return refusalCode(err)
}

func reply(c net.Conn, resp response) error {
	line, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	_ = c.SetWriteDeadline(time.Now().Add(replyTimeout))
	_, err = c.Write(append(line, '\n'))
	return err
}

// turnAway answers a connection that is not the lease with code and closes
// it. It reads nothing from the connection.
func turnAway(c net.Conn, code string) {
	_ = reply(c, response{Code: code})
	c.Close()
}

// lockedListener holds the socket lock for as long as the listener is open.
type lockedListener struct {
	net.Listener
	lock *os.File
}

// Close closes the listener, which removes the socket, and then releases the
// lock, so a waiting host binds only after the socket is gone.
func (l *lockedListener) Close() error {
	err := l.Listener.Close()
	l.lock.Close()
	return err
}

// listenRetrying binds the owner-only lease socket at path. A running host
// holds an exclusive lock on <path>.lock. A new host waits up to wait for that
// lock, because the previous host may still be stopping its services, and
// then replaces any stale socket. The returned listener holds the lock until
// it is closed or the process exits.
func listenRetrying(path string, wait time.Duration) (net.Listener, error) {
	lock, err := lockSocket(path, wait)
	if err != nil {
		return nil, err
	}
	return listenLocked(path, lock)
}

// lockSocket takes the exclusive lock on <path>.lock, waiting up to wait. It
// does not touch the socket.
func lockSocket(path string, wait time.Duration) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			lock.Close()
			return nil, fmt.Errorf("another helper host still holds the socket lock: %w", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// listenLocked replaces any stale socket at path and binds the owner-only
// lease socket. The listener keeps lock, from lockSocket, until it is closed.
func listenLocked(path string, lock *os.File) (net.Listener, error) {
	_ = os.Remove(path)
	old := syscall.Umask(0o077)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &lockedListener{Listener: ln, lock: lock}, nil
}
