/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"
)

// A deliberately tiny HTTP/1.x responder for /metrics, /healthz, and /readyz.
// It avoids linking net/http (and with it crypto/tls, HTTP/2, and MIME) into
// the static binary that runc also executes as the OCI hook. Every connection
// is bounded: at most maxHTTPConns concurrent connections (excess ones are
// closed immediately), a single deadline covering read and write, a request
// head of at most maxHTTPRequest bytes, one request per connection, and
// "Connection: close".
const (
	maxHTTPConns   = 16
	maxHTTPRequest = 4096
	httpConnTTL    = 5 * time.Second
)

type httpResponse struct {
	status      int
	contentType string
	body        []byte
	allow       bool
}

// httpHandler maps a method and path to a response; buf may be reused for the
// body.
type httpHandler func(method, path string, buf []byte) httpResponse

type httpServer struct {
	ln      net.Listener
	handler httpHandler
	sem     chan struct{}
	wg      sync.WaitGroup
}

func newHTTPServer(ln net.Listener, h httpHandler) *httpServer {
	return &httpServer{ln: ln, handler: h, sem: make(chan struct{}, maxHTTPConns)}
}

// serve accepts connections until the listener is closed.
func (s *httpServer) serve() error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			s.wg.Wait()
			return err
		}
		select {
		case s.sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		s.wg.Add(1)
		go func() {
			defer func() {
				_ = conn.Close()
				<-s.sem
				s.wg.Done()
			}()
			s.handle(conn)
		}()
	}
}

func (s *httpServer) close() error { return s.ln.Close() }

func (s *httpServer) handle(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(httpConnTTL))
	var req [maxHTTPRequest]byte
	n := 0
	for {
		m, err := conn.Read(req[n:])
		n += m
		if bytes.Contains(req[:n], []byte("\r\n\r\n")) || bytes.Contains(req[:n], []byte("\n\n")) {
			break
		}
		if err != nil {
			return
		}
		if n == len(req) {
			writeHTTP(conn, "", httpResponse{status: 431, body: []byte("request header too large\n")})
			return
		}
	}
	line := req[:n]
	if i := bytes.IndexByte(line, '\n'); i >= 0 {
		line = bytes.TrimRight(line[:i], "\r")
	}
	parts := bytes.Split(line, []byte(" "))
	if len(parts) != 3 || !bytes.HasPrefix(parts[2], []byte("HTTP/1.")) {
		writeHTTP(conn, "", httpResponse{status: 400, body: []byte("bad request\n")})
		return
	}
	method := string(parts[0])
	target := parts[1]
	if i := bytes.IndexByte(target, '?'); i >= 0 {
		target = target[:i]
	}
	var body [4096]byte
	writeHTTP(conn, method, s.handler(method, string(target), body[:0]))
}

func writeHTTP(conn net.Conn, method string, r httpResponse) {
	if r.contentType == "" {
		r.contentType = "text/plain; charset=utf-8"
	}
	var head [256]byte
	b := append(head[:0], "HTTP/1.1 "...)
	b = strconv.AppendInt(b, int64(r.status), 10)
	b = append(b, ' ')
	b = append(b, statusText(r.status)...)
	b = append(b, "\r\nContent-Type: "...)
	b = append(b, r.contentType...)
	b = append(b, "\r\nContent-Length: "...)
	b = strconv.AppendInt(b, int64(len(r.body)), 10)
	if r.allow {
		b = append(b, "\r\nAllow: GET, HEAD"...)
	}
	b = append(b, "\r\nConnection: close\r\nX-Content-Type-Options: nosniff\r\n\r\n"...)
	if method == "HEAD" {
		_, _ = conn.Write(b)
		return
	}
	bufs := net.Buffers{b, r.body}
	_, _ = bufs.WriteTo(conn)
}

func statusText(code int) string {
	switch code {
	case 200:
		return "OK"
	case 400:
		return "Bad Request"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 431:
		return "Request Header Fields Too Large"
	case 503:
		return "Service Unavailable"
	}
	return "Error"
}
