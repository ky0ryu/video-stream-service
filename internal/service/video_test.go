package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"testing"

	"github.com/ky0ryu/video-upload-service/internal/domain"
	apierror "github.com/ky0ryu/video-upload-service/internal/response"
)

// Storage mock
type mockStorage struct {
	saveErr   error
	deleteErr error
	deleteID  string
}

func (m *mockStorage) Save(ctx context.Context, id string, filename string, rdr io.Reader, size int64) error {
	return m.saveErr
}

func (m *mockStorage) Delete(ctx context.Context, folderName string, fileName string) error {
	m.deleteID = folderName
	return m.deleteErr
}

func (m *mockStorage) GetFullFilePath(folderName string, fileName string) string {
	return "/tmp/" + folderName + "/" + fileName
}

// Repository mock
type mockRepository struct {
	createErr error
	getErr    error
	video     *domain.Video
}

func (m *mockRepository) CreateVideo(ctx context.Context, v *domain.Video) error {
	m.video = v
	return m.createErr
}

func (m *mockRepository) UpdateVideoState(ctx context.Context, id string, state domain.VideoState) error {
	if m.video != nil && m.video.ID == id {
		m.video.State = state
	}
	return nil
}

func (m *mockRepository) GetVideo(ctx context.Context, id string) (*domain.Video, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.video == nil || m.video.ID != id {
		return nil, domain.ErrVideoNotFound
	}
	return m.video, nil
}

// Validator mock
type mockValidator struct {
	validateErr error
	sizeErr     error
}

func (m *mockValidator) Validate(vf *domain.VideoFile) error { return m.validateErr }
func (m *mockValidator) CheckFileSize(size int64) error      { return m.sizeErr }

func TestVideoService_UploadVideo_RollbackCompensation(t *testing.T) {
	t.Run("DB Create fails triggers file deletion", func(t *testing.T) {
		store := &mockStorage{}
		repo := &mockRepository{createErr: errors.New("database connection lost")}
		val := &mockValidator{}

		// Instantiate service under test (Asynq client left as nil for mock run)
		svc := NewVideoService(store, repo, val, nil, 10)

		vf := domain.VideoFile{
			Video: domain.Video{
				Title:            "My Test Video",
				OriginalFilename: "video.mp4",
			},
			File: nil,
			Size: 100,
		}

		_, _, err := svc.UploadVideo(context.Background(), vf)

		if err == nil {
			t.Fatal("expected UploadVideo to fail, but it return nil")
		}

		// Verify deletion compensation was executed to prevent orphaned files
		if store.deleteID == "" {
			t.Error("expected mockStorage.Delete to be triggered on DB failure, but it was not")
		}
	})
}

func TestVideoService_GetVideo(t *testing.T) {
	const id = "2b1e0a24-6c1f-4a72-9d3e-5f8a0c4b7d11"

	svc := NewVideoService(&mockStorage{},
		&mockRepository{video: &domain.Video{ID: id, Title: "t", State: domain.VideoReady}},
		&mockValidator{}, nil, 10)

	video, err := svc.GetVideo(context.Background(), id)
	if err != nil || video == nil || video.ID != id {
		t.Fatalf("GetVideo(%s) = (%v, %v), want the stored video", id, video, err)
	}

	_, err = svc.GetVideo(context.Background(), "00000000-0000-0000-0000-000000000000")
	var apiErr *apierror.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown id: err = %v, want a 404 APIError", err)
	}

	_, err = svc.GetVideo(context.Background(), "not-a-uuid")
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed id: err = %v, want a 400 APIError", err)
	}
}

func TestVideoService_MediaPath(t *testing.T) {
	const id = "2b1e0a24-6c1f-4a72-9d3e-5f8a0c4b7d11"
	svc := NewVideoService(&mockStorage{}, &mockRepository{}, &mockValidator{}, nil, 10)

	ok := []string{id + ".m3u8", "/" + id + ".m3u8", id + "0.ts", id + "12.ts"}
	for _, name := range ok {
		p, err := svc.MediaPath(id, name)
		if err != nil {
			t.Errorf("MediaPath(%q): unexpected error %v", name, err)
			continue
		}
		if p != "/tmp/"+id+"/"+path.Base(name) {
			t.Errorf("MediaPath(%q) = %q, want the artifact inside the video folder", name, p)
		}
	}

	rejected := []string{
		id + ".mp4",             // the original upload, same folder
		id + ".txt",             // anything else in that folder
		"other.m3u8",            // someone else's playlist
		id + "../../../private", // traversal, whatever the extension
	}
	for _, name := range rejected {
		if p, err := svc.MediaPath(id, name); err == nil {
			t.Errorf("MediaPath(%q) = %q, want it rejected", name, p)
		}
	}

	if _, err := svc.MediaPath("not-a-uuid", id+".m3u8"); err == nil {
		t.Error("MediaPath with a malformed id: want rejection")
	}
}
