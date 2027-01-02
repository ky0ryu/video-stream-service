// Package handler
package handler

import (
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/ky0ryu/video-upload-service/internal/domain"
	apiResponse "github.com/ky0ryu/video-upload-service/internal/response"
	"github.com/ky0ryu/video-upload-service/internal/service"
)

// The columns are TEXT, so these caps are the only thing between one request and an
// arbitrarily large row. Counted in runes: a limit in bytes would tax non-Latin titles.
const (
	maxTitleChars = 200
	maxDescChars  = 2000
)

// VideosRoute prefixes every video URL. Routes are registered from it and response bodies are built from it, so the two cannot drift.
const VideosRoute = "/videos"

type VideoHandler struct {
	service *service.VideoService
}

type uploadResponse struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

type videoResponse struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	State       string `json:"state"`
	Playlist    string `json:"playlist,omitempty"`
}

func NewVideoHandler(s *service.VideoService) *VideoHandler {
	return &VideoHandler{service: s}
}

func (v *VideoHandler) Upload(ctx *gin.Context) {
	title := ctx.PostForm("title")
	desc := ctx.PostForm("description")
	if n := utf8.RuneCountInString(title); n > maxTitleChars {
		ctx.Error(apiResponse.BadRequest(fmt.Errorf("title is %d characters, the limit is %d", n, maxTitleChars)))
		return
	}
	if n := utf8.RuneCountInString(desc); n > maxDescChars {
		ctx.Error(apiResponse.BadRequest(fmt.Errorf("description is %d characters, the limit is %d", n, maxDescChars)))
		return
	}

	// multipart file parse
	fileHeader, err := ctx.FormFile("file")
	if err != nil {
		ctx.Error(apiResponse.BadRequest(err))
		return
	}

	// open
	file, err := fileHeader.Open()
	if err != nil {
		ctx.Error(apiResponse.InternalServerError(err))
		return
	}
	defer file.Close()

	// save
	size := fileHeader.Size
	filename := fileHeader.Filename

	videoFile := domain.VideoFile{
		Video: domain.Video{
			Title:            title,
			Description:      desc,
			OriginalFilename: filename,
		},
		File: file,
		Size: size,
	}

	id, st, err := v.service.UploadVideo(ctx.Request.Context(), videoFile)
	if err != nil {
		ctx.Error(err)
		return
	}

	ctx.Header("Location", VideosRoute+"/"+id)
	ctx.JSON(http.StatusCreated, uploadResponse{
		ID:    id,
		State: st,
	})
}

// Get returns a video's metadata and transcode state, at the URL Upload advertises.
func (v *VideoHandler) Get(ctx *gin.Context) {
	video, err := v.service.GetVideo(ctx.Request.Context(), ctx.Param("id"))
	if err != nil {
		ctx.Error(err)
		return
	}

	// Do not cache the response since the video state is expected to be updated
	ctx.Header("Cache-Control", "no-store")

	resp := videoResponse{
		ID:          video.ID,
		Title:       video.Title,
		Description: video.Description,
		State:       string(video.State),
	}
	// Only advertise playback once the playlist exists
	if video.State == domain.VideoReady {
		resp.Playlist = playlistURL(video.ID)
	}
	ctx.JSON(http.StatusOK, resp)
}

// Media serves a video's HLS playlist and segments. They share a path prefix because a playlist refers to its segments by relative URI.
func (v *VideoHandler) Media(ctx *gin.Context) {
	path, err := v.service.MediaPath(ctx.Param("id"), ctx.Param("name"))
	if err != nil {
		ctx.Error(apiResponse.BadRequest(err))
		return
	}

	// Segments never change once written; the playlist is rewritten by a re-transcode.
	// public is correct only while playback stays unauthenticated.
	//
	// The media type is declared, not looked up. Go's builtin table knows neither
	// extension, so without this ServeFile sniffs the bytes: a container built on
	// alpine (no system MIME database) announces playlists as text/plain and segments
	// as application/octet-stream, and Safari refuses a playlist it is not told is a
	// playlist. Consulting the system database is no better where one exists: Go reads
	// /usr/share/mime/globs2 and /etc/mime.types, and shared-mime-info lists *.ts three
	// times at equal weight (text/vnd.trolltech.linguist, video/mp2t,
	// application/typescript) and *.m3u8 twice (audio/x-mpegurl,
	// application/vnd.apple.mpegurl), so the answer depends on line order in a file no
	// one owns. MediaPath already narrows the extension to exactly these two.
	if strings.HasSuffix(path, ".ts") {
		ctx.Header("Content-Type", "video/mp2t")
		ctx.Header("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		ctx.Header("Content-Type", "application/vnd.apple.mpegurl")
		ctx.Header("Cache-Control", "public, max-age=3600")
	}

	http.ServeFile(ctx.Writer, ctx.Request, path)
}

// filesURL builds the address of one playback file.
func filesURL(id, name string) string {
	return VideosRoute + "/" + id + "/files/" + name
}

// playlistURL returns a video's playlist address, mirroring the <id>.m3u8 name the transcoder derives from the source file and the id prefix MediaPath serves.
func playlistURL(id string) string {
	return filesURL(id, id+".m3u8")
}
