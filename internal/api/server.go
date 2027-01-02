// Package api
package api

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/ky0ryu/video-upload-service/internal/handler"
)

type APIHandler interface {
	Upload(c *gin.Context)
	Get(c *gin.Context)
	Media(c *gin.Context)
}

// Config carries everything the router needs that is not a handler. IngestToken,
// IngestRateRPS and TrustedProxies come from config.Load; see .env.example.
type Config struct {
	Port           string
	SizeLimitMB    int64
	IngestToken    string
	IngestRateRPS  float64
	TrustedProxies []string
}

type Server struct {
	engine   *gin.Engine
	port     string
	httpSrvr *http.Server
}

func sizeLimit(maxBody int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.ContentLength > maxBody {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge,
				gin.H{"error": "upload exceeds the configured size limit"})
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
		c.Next()
	}
}

func NewServer(hdlr APIHandler, cfg Config) *Server {
	// estimated file boundary, headers, text fields, etc.
	const multipartSizeOverhead = 1 << 20

	engine := gin.New()
	engine.MaxMultipartMemory = 8 << 20 // limit memory size to 8MB

	// With no trusted proxies ClientIP is the real peer address, so the throttle
	// cannot be dodged by forging X-Forwarded-For. List the proxy's CIDR when
	// something really does sit in front.
	if err := engine.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		log.Printf("trusted proxy list rejected: %v", err)
	}

	engine.Use(sizeLimit(cfg.SizeLimitMB<<20 + multipartSizeOverhead))
	engine.Use(gin.Recovery())
	engine.Use(gin.Logger())
	engine.Use(handler.ErrorHandler())

	// upload route: throttled before it is authenticated, so the token itself
	// cannot be brute forced, and both run before the body is read.
	var ingest []gin.HandlerFunc
	if cfg.IngestRateRPS > 0 {
		ingest = append(ingest, rateLimit(cfg.IngestRateRPS))
	}
	ingest = append(ingest, requireToken(cfg.IngestToken))
	engine.POST("/upload", append(ingest, hdlr.Upload)...)

	// the video resource: state, plus the addresses needed to play it
	engine.GET(handler.VideosRoute+"/:id", hdlr.Get)

	// Playback files rest under their video: a playlist refers to its segments by relative URI, so they must share a path prefix.
	// Not Static, because a video folder also holds the original upload; service.MediaPath decides what is readable.
	engine.GET(handler.VideosRoute+"/:id/files/:name", hdlr.Media)

	return &Server{
		engine: engine,
		port:   cfg.Port,
		httpSrvr: &http.Server{
			Addr:    ":" + cfg.Port,
			Handler: engine,
			// The header phase gets its own, much tighter, deadline. Left at zero Go
			// reuses ReadTimeout for reading request headers (Server.readHeaderTimeout),
			// so a client that sends "POST /upload HTTP/1.1" and then trickles one
			// header byte a minute would hold a connection, a goroutine and a read
			// buffer for ten minutes each. Neither the throttle nor the token check can
			// help: both run after the headers are complete. Go re-arms ReadTimeout for
			// the body, so a legitimately slow 1 GB upload keeps its ten minutes.
			ReadHeaderTimeout: 20 * time.Second,
			ReadTimeout:       10 * time.Minute,
			WriteTimeout:      10 * time.Minute,
			IdleTimeout:       120 * time.Second,
		},
	}
}

func (srvr *Server) Run() error {
	return srvr.httpSrvr.ListenAndServe()
}

func (srvr *Server) Shutdown(ctx context.Context) error {
	if srvr.httpSrvr != nil {
		return srvr.httpSrvr.Shutdown(ctx)
	}
	return nil
}
