// SPDX-License-Identifier: AGPL-3.0-only

package grpcws

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const Path = "/grpc"

func Dialer(url string, hc *http.Client) func(ctx context.Context, _ string) (net.Conn, error) {
	return func(ctx context.Context, _ string) (net.Conn, error) {
		ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: hc})
		if err != nil {
			return nil, err
		}
		return websocket.NetConn(context.Background(), ws, websocket.MessageBinary), nil
	}
}

// Listen gives the connections of gRPC that come in on ln, those that speak it
// at once and those that a WebSocket carries.
func Listen(ctx context.Context, ln net.Listener) net.Listener {
	ended, end := context.WithCancelCause(context.Background())
	l := &listener{Listener: ln, conns: make(chan net.Conn), ended: ended}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PRI" {
			if c, buffered, err := http.NewResponseController(w).Hijack(); err == nil {
				l.push(&direct{c, io.MultiReader(strings.NewReader("PRI * HTTP/2.0\r\n\r\n"), buffered)})
			}
			return
		}
		if r.URL.Path != Path {
			http.NotFound(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		l.push(websocket.NetConn(ctx, ws, websocket.MessageBinary))
	})}
	go func() {
		stop := context.AfterFunc(ctx, func() { srv.Close() })
		defer stop()
		end(srv.Serve(ln))
		srv.Close()
	}()
	return l
}

type direct struct {
	net.Conn
	r io.Reader
}

func (d *direct) Read(b []byte) (int, error) { return d.r.Read(b) }

type listener struct {
	net.Listener
	conns chan net.Conn
	ended context.Context
}

func (l *listener) push(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.ended.Done():
		c.Close()
	}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.ended.Done():
		return nil, context.Cause(l.ended)
	}
}
