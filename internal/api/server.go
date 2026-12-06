// Package api
package api

import (
	"context"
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

func NewServer(hdlr APIHandler, port string, sizeLimitMB int64) *Server {
	// estimated file boundary, headers, text fields, etc.
	const multipartSizeOverhead = 1 << 20

	engine := gin.New()
	engine.MaxMultipartMemory = 8 << 20 // limit memory size to 8MB
	engine.Use(sizeLimit(sizeLimitMB<<20 + multipartSizeOverhead))
	engine.Use(gin.Recovery())
	engine.Use(gin.Logger())
	engine.Use(handler.ErrorHandler())

	// upload route
	engine.POST("/upload", hdlr.Upload)

	// the video resource: state, plus the addresses needed to play it
	engine.GET(handler.VideosRoute+"/:id", hdlr.Get)

	// Playback files rest under their video: a playlist refers to its segments by relative URI, so they must share a path prefix.
	// Not Static, because a video folder also holds the original upload; service.MediaPath decides what is readable.
	engine.GET(handler.VideosRoute+"/:id/files/:name", hdlr.Media)

	return &Server{
		engine: engine,
		port:   port,
		httpSrvr: &http.Server{
			Addr:         ":" + port,
			Handler:      engine,
			ReadTimeout:  10 * time.Minute,
			WriteTimeout: 10 * time.Minute,
			IdleTimeout:  120 * time.Second,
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
