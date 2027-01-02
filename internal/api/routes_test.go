package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/ky0ryu/video-upload-service/internal/domain"
	"github.com/ky0ryu/video-upload-service/internal/handler"
	"github.com/ky0ryu/video-upload-service/internal/service"
	"github.com/ky0ryu/video-upload-service/internal/storage"
)

const (
	testID     = "2b1e0a24-6c1f-4a72-9d3e-5f8a0c4b7d11" // transcoded, ready
	testID2    = "9f8e7d6c-5b4a-3210-fedc-ba9876543210" // never uploaded
	testIDBusy = "5c4b3a21-0d9e-4f88-9a77-1b6c2e5d0f44" // uploaded, still transcoding
	storedExt  = ".mp4"
)

// inMemoryRepo is a domain.VideoRepository fake: enough to serve reads without a
// database, so the route table and the delivery path are what is under test.
type inMemoryRepo struct {
	videos map[string]*domain.Video
}

func (r *inMemoryRepo) CreateVideo(ctx context.Context, v *domain.Video) error {
	r.videos[v.ID] = v
	return nil
}

func (r *inMemoryRepo) UpdateVideoState(ctx context.Context, id string, state domain.VideoState) error {
	if v, ok := r.videos[id]; ok {
		v.State = state
	}
	return nil
}

func (r *inMemoryRepo) GetVideo(ctx context.Context, id string) (*domain.Video, error) {
	v, ok := r.videos[id]
	if !ok {
		return nil, domain.ErrVideoNotFound
	}
	return v, nil
}

type passValidator struct{}

func (passValidator) Validate(vf *domain.VideoFile) error { return nil }
func (passValidator) CheckFileSize(size int64) error      { return nil }

// rejectValidator refuses every file with its own status, so a request that cleared
// the handler's field caps is recognisable as 415 without needing Redis downstream.
type rejectValidator struct{}

func (rejectValidator) Validate(vf *domain.VideoFile) error { return errors.New("no file passes here") }
func (rejectValidator) CheckFileSize(size int64) error      { return nil }

func filesURL(id, name string) string {
	return handler.VideosRoute + "/" + id + "/files/" + name
}

const testToken = "test-ingest-token"

func testConfig() Config {
	return Config{Port: "0", SizeLimitMB: 10, IngestToken: testToken}
}

// testEnv is the running server plus the fixtures the assertions reach into.
type testEnv struct {
	*httptest.Server
	repo *inMemoryRepo
}

// newTestServer boots the real router over a real LocalStorage rooted in a temp dir.
// NewServer is where an incompatible route registration would panic, so simply
// building it is part of every assertion here.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newTestEnvWith(t, testConfig()).Server
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, testConfig())
}

func newTestEnvWith(t *testing.T, cfg Config) *testEnv {
	t.Helper()
	return newTestEnvWithValidator(t, cfg, passValidator{})
}

func newTestEnvWithValidator(t *testing.T, cfg Config, validator domain.VideoValidator) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	base := t.TempDir()
	repo := &inMemoryRepo{videos: map[string]*domain.Video{
		testID: {
			ID:               testID,
			Title:            "delivery test",
			Description:      "describing it",
			State:            domain.VideoReady,
			OriginalFilename: "clip.mp4",
			StoredFilename:   testID + storedExt,
		},
		testIDBusy: {
			ID:               testIDBusy,
			Title:            "still cooking",
			State:            domain.VideoTranscoding,
			OriginalFilename: "clip.mp4",
			StoredFilename:   testIDBusy + storedExt,
		},
	}}

	hdlr := handler.NewVideoHandler(
		service.NewVideoService(storage.NewLocalStorage(base), repo, validator, nil, 10),
	)

	srv := httptest.NewServer(NewServer(hdlr, cfg).engine)
	t.Cleanup(srv.Close)

	// transcode output plus the original upload, in the same folder, exactly as the
	// worker leaves them: only the playlist and segments may be reachable.
	dir := filepath.Join(base, testID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	files := map[string]string{
		testID + storedExt: "ORIGINAL BYTES",
		testID + ".m3u8":   "#EXTM3U\n#EXT-X-VERSION:3\n" + testID + "0.ts\n" + testID + "1.ts\n",
		testID + "0.ts":    "SEGMENT ZERO",
		testID + "1.ts":    "SEGMENT ONE",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// something outside the per-video folder that must never be served
	if err := os.WriteFile(filepath.Join(base, "private.txt"), []byte("SECRET"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	return &testEnv{Server: srv, repo: repo}
}

// postUpload posts a multipart upload with the given fields and bearer token. With
// withFile false only the text fields are sent, which is the cheapest way to tell
// "the guard stopped me" (401) from "the handler stopped me" (400). The body stays
// tiny: the point is which layer says no, not the payload.
func postUpload(t *testing.T, url, token string, fields map[string]string, withFile bool) (int, string) {
	t.Helper()

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write field %s: %v", name, err)
		}
	}
	if withFile {
		part, err := writer.CreateFormFile("file", "clip.mp4")
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := part.Write([]byte("BYTES")); err != nil {
			t.Fatalf("write part: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got)
}

// fetch returns status, body and any Location header. follow=false keeps redirects
// visible instead of chasing them, which matters for the traversal cases.
func fetch(t *testing.T, url string, follow bool) (int, string, string) {
	t.Helper()
	client := &http.Client{}
	if !follow {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header.Get("Location")
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	code, body, _ := fetch(t, url, true)
	return code, body
}

func TestGetVideoRoute_ServesTheAdvertisedResource(t *testing.T) {
	srv := newTestServer(t)

	code, body := get(t, srv.URL+handler.VideosRoute+"/"+testID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", code, body)
	}
	for _, want := range []string{testID, "delivery test", "describing it", string(domain.VideoReady)} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q missing %q", body, want)
		}
	}
}

func TestGetVideoRoute_UnknownIDIs404NotAMissingRoute(t *testing.T) {
	srv := newTestServer(t)

	// A route that does not exist would also be a 404, but with the engine's default
	// empty body. The rendered JSON is what proves GET /videos/:id is registered.
	code, body := get(t, srv.URL+handler.VideosRoute+"/"+testID2)
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %q)", code, body)
	}
	if !strings.Contains(body, "Video not found") {
		t.Errorf("body %q: want the rendered 404 from ErrorHandler, got a bare 404", body)
	}
}

func TestGetVideoRoute_MalformedIDIs400(t *testing.T) {
	srv := newTestServer(t)

	if code, body := get(t, srv.URL+handler.VideosRoute+"/not-a-uuid"); code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %q)", code, body)
	}
}

// The point of the nested design: the representation hands the client every other
// URL, so nothing outside the API has to be guessed.
func TestGetVideoRoute_PointsAtItsOwnPlaylist(t *testing.T) {
	srv := newTestServer(t)

	code, body := get(t, srv.URL+handler.VideosRoute+"/"+testID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", code, body)
	}
	want := handler.VideosRoute + "/" + testID + "/files/" + testID + ".m3u8"
	if !strings.Contains(body, want) {
		t.Fatalf("body %q missing playlist URL %q", body, want)
	}

	// and the address we advertised must actually serve
	if code, body := get(t, srv.URL+want); code != http.StatusOK || !strings.Contains(body, "#EXTM3U") {
		t.Fatalf("advertised playlist: status %d body %q", code, body)
	}
}

// A video that cannot play yet must not advertise an address that 404s.
func TestGetVideoRoute_NoPlaylistBeforeReady(t *testing.T) {
	srv := newTestServer(t)

	code, body := get(t, srv.URL+handler.VideosRoute+"/"+testIDBusy)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", code, body)
	}
	if strings.Contains(body, "playlist") {
		t.Errorf("state %s must not carry a playlist: %q", domain.VideoTranscoding, body)
	}
}

func TestMediaRoute_ServesPlaylistAndSegments(t *testing.T) {
	srv := newTestServer(t)

	cases := map[string]string{
		testID + ".m3u8": "#EXTM3U",
		testID + "0.ts":  "SEGMENT ZERO",
		testID + "1.ts":  "SEGMENT ONE",
	}
	for name, want := range cases {
		code, body := get(t, srv.URL+filesURL(testID, name))
		if code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", name, code)
			continue
		}
		if !strings.Contains(body, want) {
			t.Errorf("GET %s: body %q missing %q", name, body, want)
		}
	}
}

// HLS playlists reference segments by relative URI. This is the assertion that the
// nested route shape is not merely pretty: resolving the served manifest the way a
// player would must land on registered routes.
func TestMediaRoute_PlaylistSegmentURIsResolve(t *testing.T) {
	srv := newTestServer(t)

	playlistURL := srv.URL + filesURL(testID, testID+".m3u8")
	code, body := get(t, playlistURL)
	if code != http.StatusOK {
		t.Fatalf("playlist: status = %d, want 200", code)
	}

	base, err := url.Parse(playlistURL)
	if err != nil {
		t.Fatalf("parse playlist url: %v", err)
	}

	segments := 0
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		segments++
		ref, err := url.Parse(line)
		if err != nil {
			t.Fatalf("parse segment uri %q: %v", line, err)
		}
		target := base.ResolveReference(ref)
		code, body := get(t, target.String())
		if code != http.StatusOK {
			t.Errorf("segment %q resolved to %s: status %d, want 200", line, target, code)
		}
		if !strings.HasPrefix(body, "SEGMENT") {
			t.Errorf("segment %q resolved to %s: body %q", line, target, body)
		}
	}
	if segments != 2 {
		t.Fatalf("resolved %d segments from the playlist, expected 2", segments)
	}
}

// The upload handler writes the source file into the same folder as the HLS output,
// so the playback route must not be a window onto it.
func TestMediaRoute_DoesNotServeTheOriginalUpload(t *testing.T) {
	srv := newTestServer(t)

	code, body := get(t, srv.URL+filesURL(testID, testID+storedExt))
	if code == http.StatusOK || strings.Contains(body, "ORIGINAL BYTES") {
		t.Fatalf("original upload is reachable: status %d body %q", code, body)
	}
}

func TestMediaRoute_RejectsNonArtifactsAndTraversal(t *testing.T) {
	srv := newTestServer(t)

	cases := map[string]string{
		"parent traversal, encoded": srv.URL + filesURL(testID, "%2e%2e%2fprivate.txt"),
		"two levels up, encoded":    srv.URL + filesURL(testID, "..%2f..%2fprivate.txt"),
		"playlist of another video": srv.URL + filesURL(testID, testID2+".m3u8"),
		"no extension":              srv.URL + filesURL(testID, "playlist"),
		"trailing slash only":       srv.URL + filesURL(testID, ""),
	}
	for label, url := range cases {
		// no redirect following: a 3xx that lands on the sentinel is still a leak
		code, body, loc := fetch(t, url, false)
		if code == http.StatusOK || strings.Contains(body, "SECRET") || strings.Contains(loc, "private.txt") {
			t.Errorf("%s: leaked, status %d body %q location %q", label, code, body, loc)
		}
	}
}

func TestMediaRoute_UnknownVideoIs404(t *testing.T) {
	srv := newTestServer(t)

	if code, _ := get(t, srv.URL+filesURL(testID2, testID2+".m3u8")); code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}
}

// Caching policy is per kind of response, and it is a header we set, not something a
// proxy or a browser can be trusted to infer.
func TestCachePolicyPerResponseKind(t *testing.T) {
	srv := newTestServer(t)

	cases := []struct {
		label    string
		url      string
		contains []string
		absent   []string
	}{
		{"status json", srv.URL + handler.VideosRoute + "/" + testID,
			[]string{"no-store"}, []string{"immutable", "max-age=31536000"}},
		{"playlist", srv.URL + filesURL(testID, testID+".m3u8"),
			[]string{"max-age=3600"}, []string{"immutable"}},
		{"segment", srv.URL + filesURL(testID, testID+"0.ts"),
			[]string{"max-age=31536000", "immutable"}, []string{"no-store"}},
	}
	for _, tc := range cases {
		resp, err := http.Get(tc.url)
		if err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		resp.Body.Close()
		got := resp.Header.Get("Cache-Control")
		for _, want := range tc.contains {
			if !strings.Contains(got, want) {
				t.Errorf("%s: Cache-Control %q missing %q", tc.label, got, want)
			}
		}
		for _, no := range tc.absent {
			if strings.Contains(got, no) {
				t.Errorf("%s: Cache-Control %q must not contain %q", tc.label, got, no)
			}
		}
	}
}

// A player believes Content-Type: a playlist that arrives as text/plain is a document,
// not a stream, and Safari simply declines to play it. The type is therefore declared
// rather than inferred (see the note in Media), and the exact strings the HLS spec
// registers are asserted here -- a plausible-but-wrong type fails on a phone in Safari
// and nowhere else.
func TestServedPlaybackFileContentType(t *testing.T) {
	srv := newTestServer(t)

	cases := []struct {
		label string
		url   string
		want  string
	}{
		{"playlist", srv.URL + filesURL(testID, testID+".m3u8"), "application/vnd.apple.mpegurl"},
		{"segment", srv.URL + filesURL(testID, testID+"0.ts"), "video/mp2t"},
	}
	for _, tc := range cases {
		resp, err := http.Get(tc.url)
		if err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: read body: %v", tc.label, err)
		}
		// A 404 would make the header assertion vacuous.
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.label, resp.StatusCode)
		}
		got := resp.Header.Get("Content-Type")
		if got != tc.want {
			t.Errorf("%s: Content-Type = %q, want %q", tc.label, got, tc.want)
		}
		if sniffed := http.DetectContentType(body); sniffed == got {
			t.Errorf("%s: Content-Type %q matches what sniffing the body produces, so it is not evidence the handler declared it", tc.label, got)
		}
	}
}

// Declaring a type by hand must not cost the byte ranges hls.js and Safari use to seek,
// which is the other thing ServeFile was doing right and could stop doing.
func TestServedPlaybackFileStillServesRanges(t *testing.T) {
	srv := newTestServer(t)

	req, err := http.NewRequest(http.MethodGet, srv.URL+filesURL(testID, testID+"0.ts"), nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Range", "bytes=0-3")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("range request: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	if len(body) != 4 {
		t.Errorf("body = %d bytes, want the 4 requested", len(body))
	}
	if got := resp.Header.Get("Content-Range"); !strings.HasPrefix(got, "bytes 0-3/") {
		t.Errorf("Content-Range = %q, want it to begin %q", got, "bytes 0-3/")
	}
	if got := resp.Header.Get("Content-Type"); got != "video/mp2t" {
		t.Errorf("Content-Type = %q on the partial response, want %q", got, "video/mp2t")
	}
}
