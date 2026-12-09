package transcoder

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/ky0ryu/video-upload-service/internal/domain"
	"github.com/ky0ryu/video-upload-service/internal/task"
)

// fakeRepo refuses work on a dead context the way pgx does, so a write that ignores
// cancellation is distinguishable from one that does not.
type fakeRepo struct {
	states []domain.VideoState
	err    error
	block  bool
	after  func(domain.VideoState)
}

func (f *fakeRepo) CreateVideo(context.Context, *domain.Video) error { return nil }

func (f *fakeRepo) GetVideo(context.Context, string) (*domain.Video, error) { return nil, nil }

func (f *fakeRepo) UpdateVideoState(ctx context.Context, _ string, state domain.VideoState) error {
	if f.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.err != nil {
		return f.err
	}
	f.states = append(f.states, state)
	if f.after != nil {
		f.after(state)
	}
	return nil
}

// The stranding, end to end: asynq cancels the task context while ffmpeg is running, so
// the terminal write lands on a dead context. If that write is lost the row reads
// "transcoding" forever and the API never hands out a playlist.
func TestTerminalWriteSurvivesCancellationMidEncode(t *testing.T) {
	repo := &fakeRepo{}
	vt := &VideoTranscoder{Repo: repo}

	ctx, cancel := context.WithCancel(context.Background())
	repo.after = func(state domain.VideoState) {
		if state == domain.VideoTranscoding {
			cancel()
		}
	}

	payload, err := json.Marshal(task.TranscodeVideoPayload{VideoID: "some-id", SaveDir: "no-such-file.mp4"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	if err := vt.TranscodeVideo(ctx, asynq.NewTask(task.TypeTranscodeVideoType, payload)); err == nil {
		t.Fatal("TranscodeVideo succeeded with no input file")
	}
	if !slices.Contains(repo.states, domain.VideoFailed) {
		t.Errorf("states written = %v, want the row to end in failed", repo.states)
	}
}

// Guards the test below against passing vacuously: a write made on the task context after
// asynq cancelled it is a real failure, which is how rows used to end up stuck.
func TestWriteOnACancelledContextFails(t *testing.T) {
	repo := &fakeRepo{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := repo.UpdateVideoState(ctx, "id", domain.VideoFailed); err == nil {
		t.Fatal("fake repo accepted a cancelled context")
	}
}

func TestMarkFinalStateSurvivesTaskCancellation(t *testing.T) {
	repo := &fakeRepo{}
	vt := &VideoTranscoder{Repo: repo}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := vt.markFinalState(ctx, "id", domain.VideoFailed); err != nil {
		t.Fatalf("markFinalState on a cancelled task context: %v", err)
	}
	if len(repo.states) != 1 || repo.states[0] != domain.VideoFailed {
		t.Errorf("states written = %v, want [failed]", repo.states)
	}
}

func TestMarkFinalStateIsBounded(t *testing.T) {
	stateWriteTimeout = 50 * time.Millisecond
	defer func() { stateWriteTimeout = 5 * time.Second }()

	vt := &VideoTranscoder{Repo: &fakeRepo{block: true}}

	if err := vt.markFinalState(context.Background(), "id", domain.VideoReady); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("markFinalState = %v, want it to give up on its own deadline", err)
	}
}

// The write used to be printed and ignored, leaving a row that claims to be transcoding
// while nothing runs and ffmpeg never starts.
func TestTranscodeAbortsWhenTheTranscodingWriteFails(t *testing.T) {
	repo := &fakeRepo{err: errors.New("db down")}
	vt := &VideoTranscoder{Repo: repo}

	payload, err := json.Marshal(task.TranscodeVideoPayload{VideoID: "some-id", SaveDir: "no-such-file.mp4"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	err = vt.TranscodeVideo(context.Background(), asynq.NewTask(task.TypeTranscodeVideoType, payload))
	if err == nil {
		t.Fatal("TranscodeVideo reported success with a dead database and no input file")
	}
	if !strings.Contains(err.Error(), "transcoding") {
		t.Errorf("error = %v, want it to name the state write that failed", err)
	}
	if len(repo.states) != 0 {
		t.Errorf("states written = %v, want none", repo.states)
	}
}
