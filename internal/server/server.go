// Package server is a line-oriented TCP front end for a store.
//
// It is a local dev server, not an internet-facing service. It has no
// auth and no TLS. Listen refuses any address that is not a loopback host.
// Each connection is handled on its own goroutine. Store methods are safe
// for concurrent callers, so the handlers share one database.
package server

import (
	"bufio"
	"errors"
	"io"
	"net"
	"sync"

	"flint-kv/internal/store"
)

const (
	// DefaultAddr is the listen address used when none is given.
	DefaultAddr = "127.0.0.1:7379"

	// maxLine is the longest command the server will read.
	maxLine = 1 << 20
)

// Server answers the line protocol on one listening socket.
// Closing the server does not close the database.
type Server struct {
	db *store.DB
	ln net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

// Listen opens addr and returns a server that reads and writes db.
// addr must name a loopback host, such as 127.0.0.1:7379 or localhost:7379.
// An empty addr uses DefaultAddr. A port of 0 chooses a free port.
func Listen(db *store.DB, addr string) (*Server, error) {
	if db == nil {
		return nil, errors.New("server: nil database")
	}
	if addr == "" {
		addr = DefaultAddr
	}
	if err := requireLoopback(addr); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{
		db:    db,
		ln:    ln,
		conns: make(map[net.Conn]struct{}),
	}, nil
}

// Addr reports the address Listen bound, including a port the kernel chose.
func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

// Serve accepts connections until Close.
// A closed listener makes Serve return nil.
func (s *Server) Serve() error {
	defer s.wg.Wait()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if s.isClosed() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if !s.track(conn) {
			conn.Close()
			continue
		}
		go s.handle(conn)
	}
}

// Close stops new connections and unblocks clients already connected.
// It is safe to call more than once. The database stays open.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()

	err := s.ln.Close()
	for c := range conns {
		c.Close()
	}
	return err
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// track registers conn so Close can unblock it.
// It returns false when the server is already stopping.
func (s *Server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.wg.Add(1)
	s.conns[conn] = struct{}{}
	return true
}

func (s *Server) handle(conn net.Conn) {
	defer s.wg.Done()
	defer s.drop(conn)

	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 4096), maxLine)
	for sc.Scan() {
		resp := handleLine(s.db, sc.Text())
		if resp == "" {
			continue
		}
		if _, err := io.WriteString(conn, resp+"\n"); err != nil {
			return
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		io.WriteString(conn, "ERR line too long\n")
	}
}

func (s *Server) drop(conn net.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	conn.Close()
}
