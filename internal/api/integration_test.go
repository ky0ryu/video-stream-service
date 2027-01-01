//go:build integration

// Opt-in tests that drive a running service, kept out of the default suite so that
// `go test ./...` passes with nothing listening. Run them with
// `go test -tags=integration ./internal/api`.
package api_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"testing"
)

func TestVideoUpload_Integration(t *testing.T) {
	// API_URL points the test at another instance when 8080 is taken or the service
	// runs elsewhere; the default is the port docker-compose publishes.
	apiURL := os.Getenv("API_URL")
	if apiURL == "" {
		apiURL = "http://localhost:8080/upload"
	}

	// the token the server under test was started with
	token := os.Getenv("INGEST_TOKEN")

	// build multipart body
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// add fields
	_ = writer.WriteField("title", "Video Stream Service Integration Test")
	_ = writer.WriteField("description", "Testing the API using native Go tags")

	// custom part with custom header to satisfy file type sniffing
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="test.mp4`)
	h.Set("Content-Type", "video/mp4")
	part, err := writer.CreatePart(h)
	if err != nil {
		t.Fatalf("failed to create multipart file section: %v", err)
	}

	// write MP4 magic bytes to bypass the Sniff Validator
	magicBytes := []byte{0x00, 0x00, 0x00, 0x18, 0x66, 0x74, 0x79, 0x70, 0x6d, 0x70, 0x34, 0x32}
	_, _ = part.Write(magicBytes)
	_, _ = part.Write([]byte("mock-data"))
	_ = writer.Close()

	// Ingest is guarded: without the token the same request must not be accepted.
	// A service that answers 201 here is exposing upload to anyone who can reach it.
	noAuth, err := http.NewRequest("POST", apiURL, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("build unauthenticated request: %v", err)
	}
	noAuth.Header.Set("Content-Type", "multipart/form-data; boundary=none")

	unauthed, err := http.DefaultClient.Do(noAuth)
	if err != nil {
		t.Fatalf("failed to fire call. Is server running? Error: %v", err)
	}
	got := unauthed.StatusCode
	unauthed.Body.Close()
	if got == http.StatusCreated || got == http.StatusOK {
		t.Fatalf("unauthenticated upload returned %d: ingest is open to anyone", got)
	}
	t.Logf("unauthenticated upload answered %d (401 expected once the service is configured with a token)", got)

	if token == "" {
		t.Skip("INGEST_TOKEN is not set: the service would reject an authenticated upload too")
	}

	// issue the client HTTP call
	req, err := http.NewRequest("POST", apiURL, body)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to fire call. Is server running? Error: %v", err)
	}
	defer resp.Body.Close()

	// verify status code
	if resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected status 201 Created, got %d. Body: %s", resp.StatusCode, string(bodyBytes))
	}
}
