package api

import (
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ky0ryu/video-upload-service/internal/domain"
	"github.com/ky0ryu/video-upload-service/internal/handler"
	"github.com/ky0ryu/video-upload-service/internal/service"
	"github.com/ky0ryu/video-upload-service/internal/storage"
)

// buildServer wires the real router over the in-memory fakes but keeps the *Server,
// because the timeouts live on http.Server and newTestEnvWithValidator throws that
// away (the route tests only ever need .engine).
func buildServer(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	repo := &inMemoryRepo{videos: map[string]*domain.Video{}}
	hdlr := handler.NewVideoHandler(
		service.NewVideoService(storage.NewLocalStorage(t.TempDir()), repo, passValidator{}, nil, 10),
	)
	return NewServer(hdlr, testConfig())
}

// TestServerBoundsTheHeaderPhase pins the timeout split that a slow client depends on.
// Go reads request headers under ReadHeaderTimeout and falls back to ReadTimeout when
// it is zero (Server.readHeaderTimeout in net/http), so an unset field hands a client
// that trickles one header byte per minute the entire ten minute upload budget per
// connection. The throttle and the token check cannot intervene: both run after the
// headers are already complete.
func TestServerBoundsTheHeaderPhase(t *testing.T) {
	h := buildServer(t).httpSrvr

	if h.ReadHeaderTimeout <= 0 {
		t.Fatal("ReadHeaderTimeout unset: a stalled header would inherit ReadTimeout")
	}
	if h.ReadHeaderTimeout >= h.ReadTimeout {
		t.Fatalf("ReadHeaderTimeout = %v, want tighter than ReadTimeout %v", h.ReadHeaderTimeout, h.ReadTimeout)
	}
	if h.ReadHeaderTimeout > time.Minute {
		t.Fatalf("ReadHeaderTimeout = %v, want well under a minute: headers are small and should arrive at once", h.ReadHeaderTimeout)
	}

	// The body budget has to survive the fix, or a slow large upload starts failing
	// twenty seconds in: Go re-arms ReadTimeout once the headers are done.
	if h.ReadTimeout < 10*time.Minute {
		t.Fatalf("ReadTimeout = %v, want at least 10min so SIZE_LIMIT_MB uploads can be slow", h.ReadTimeout)
	}
	for name, d := range map[string]time.Duration{
		"WriteTimeout": h.WriteTimeout,
		"IdleTimeout":  h.IdleTimeout,
	} {
		if d <= 0 {
			t.Errorf("%s = %v, want it set: zero means no deadline at all", name, d)
		}
	}
}

// TestServerDropsStalledRequestHeaders demonstrates the behaviour rather than the
// field: a client that opens a request and stops mid-header is hung up on, not waited
// for. The deadline is short only to keep the test fast; the value shipped is the one
// asserted above.
func TestServerDropsStalledRequestHeaders(t *testing.T) {
	const deadline = 100 * time.Millisecond

	srv := httptest.NewUnstartedServer(buildServer(t).engine)
	srv.Config.ReadHeaderTimeout = deadline
	srv.Start()
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Content-Length promises a body that will never be reached: the header block
	// itself is what stays unfinished.
	if _, err := conn.Write([]byte("POST /upload HTTP/1.1\r\nHost: example\r\nContent-Length: 1000000\r\nX-Trickle: ")); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	_, rerr := conn.Read(make([]byte, 1))
	var nerr net.Error
	if errors.As(rerr, &nerr) && nerr.Timeout() {
		t.Fatal("still waiting after 5s: the server kept a half-sent request open instead of dropping it")
	}
	if rerr != io.EOF {
		t.Fatalf("want EOF from the server, got %v", rerr)
	}
}
