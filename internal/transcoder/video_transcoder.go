package transcoder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/ky0ryu/video-upload-service/internal/domain"
	"github.com/ky0ryu/video-upload-service/internal/task"
)

// stateWriteTimeout bounds the write that records a terminal state, so a stalled
// connection cannot hold a worker open past the encode.
var stateWriteTimeout = 5 * time.Second

type VideoTranscoder struct {
	Repo domain.VideoRepository
}

func (vt *VideoTranscoder) TranscodeVideo(ctx context.Context, t *asynq.Task) error {
	var p task.TranscodeVideoPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		// malformed payload
		return fmt.Errorf("invalid payload: %w", asynq.SkipRetry)
	}

	if err := vt.Repo.UpdateVideoState(ctx, p.VideoID, domain.VideoTranscoding); err != nil {
		// video status update has failed, return pre-transcoding error
		return fmt.Errorf("mark %s transcoding failed: %w", p.VideoID, err)
	}

	path := strings.TrimSuffix(p.SaveDir, filepath.Ext(p.SaveDir)) + ".m3u8"

	fmt.Printf("transcode video: %v : %v\n", p.VideoID, path)
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin", "-y", "-loglevel", "error",
		"-i", p.SaveDir,
		"-threads", "1",
		"-vf", "scale=-2:720",
		"-c:v", "libx264", "-preset", "fast", "-crf", "23",
		"-c:a", "aac",
		"-hls_time", "4", "-hls_list_size", "0",
		"-f", "hls",
		path,
	)

	// capture the cmd error thru a buffer
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if updErr := vt.markFinalState(ctx, p.VideoID, domain.VideoFailed); updErr != nil {
			fmt.Printf("failed to update state: %v\n", updErr)
		}
		return fmt.Errorf("ffmpeg failed: %w: %s", err, stderr.String())
	}

	if updErr := vt.markFinalState(ctx, p.VideoID, domain.VideoReady); updErr != nil {
		return fmt.Errorf("transcode successful but failed to mark ready: %w", updErr)
	}
	return nil
}

// markFinalState writes a state on a copy of the task context that ignores cancellation.
func (vt *VideoTranscoder) markFinalState(ctx context.Context, id string, state domain.VideoState) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stateWriteTimeout)
	defer cancel()
	return vt.Repo.UpdateVideoState(ctx, id, state)
}
