package lecture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"monitoring_backend/internal/domain"
)

const recoveryInterval = 5 * time.Second
const runStartGrace = 30 * time.Second

type recognizingLecture struct {
	LectureID int64  `json:"lecture_id"`
	RunID     string `json:"run_id"`
	Running   *bool  `json:"running"`
	InQueue   string `json:"in_queue"`
	OutQueue  string `json:"out_queue"`
}

// Maintain recovers result consumers after a backend restart and closes runs
// whose stop notification was lost. Unreachable/invalid status never means stopped.
func (m *Manager) Maintain(ctx context.Context, statusURL string) {
	defer m.closeConsumers()
	client := &http.Client{Timeout: 5 * time.Second}
	ticker := time.NewTicker(recoveryInterval)
	defer ticker.Stop()
	for {
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := m.reconcile(checkCtx, client, statusURL, time.Now())
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("lecture_recovery_failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) reconcile(ctx context.Context, client *http.Client, statusURL string, checkedAt time.Time) error {
	lectures, statusErr := readRecognizingStatus(ctx, client, statusURL)
	m.mu.Lock()
	defer m.mu.Unlock()
	// An unsuccessful check immediately invalidates the previous snapshot.
	m.snapshot = recognitionSnapshot{checkedAt: checkedAt}
	if statusErr != nil && m.drains == nil {
		return statusErr
	}
	live := make(map[int64]map[string]string)
	for key, item := range lectures {
		if !*item.Running {
			continue
		}
		// Tracking appends the UUID of the run to its input queue name.
		// Legacy queues have no UUID suffix and use the empty run ID.
		runID := key.runID
		if err := m.lectures.SetRunFinished(ctx, item.LectureID, runID, false); err != nil {
			if errors.Is(err, domain.ErrLectureRunFinished) || errors.Is(err, pgx.ErrNoRows) {
				continue // A stop may have committed while the HTTP snapshot was in flight.
			}
			return err
		}
		if live[item.LectureID] == nil {
			live[item.LectureID] = make(map[string]string)
		}
		live[item.LectureID][runID] = item.OutQueue
	}
	runs, err := m.lectures.ListMonitoredRuns(ctx)
	if err != nil {
		return err
	}
	active := make(map[runKey]struct{}, len(runs))
	for _, run := range runs {
		if !run.Interrupted {
			active[runKey{run.LectureID, run.RunID}] = struct{}{}
		}
	}
	// The finish transaction may have committed even if the request was canceled
	// before the manager could remove its in-memory subscription.
	for id, current := range m.running {
		for runID := range current.runs {
			if _, ok := active[runKey{id, runID}]; !ok {
				m.releaseRun(id, runID)
			}
		}
	}
	for _, run := range runs {
		if run.Interrupted {
			continue // Already reported as interrupted until recovery, replacement, or explicit stop.
		}
		queue := run.DrainQueue
		if queue == "" {
			queue = live[run.LectureID][run.RunID]
		}
		if queue != "" {
			current, exists := m.running[run.LectureID]
			if exists && current.queue != queue {
				return fmt.Errorf("lecture %d uses a different results queue", run.LectureID)
			}
			if !exists {
				current = m.startConsumer(run.LectureID, queue)
			}
			current.runs[run.RunID] = struct{}{}
			continue
		}
		if statusErr != nil {
			continue
		}
		// A start that raced with the snapshot has not had time to appear in it.
		if run.StartedAt.After(checkedAt.Add(-runStartGrace)) {
			continue
		}
		if err := m.lectures.InterruptRun(ctx, run.LectureID, run.RunID); err != nil {
			return err
		}
		m.releaseRun(run.LectureID, run.RunID)
		slog.Warn("lecture_run_interrupted", "lecture_id", run.LectureID, "run_id", run.RunID)
	}
	m.snapshot.lectures = lectures
	return statusErr
}

func readRecognizingStatus(ctx context.Context, client *http.Client, url string) (map[runKey]recognizingLecture, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("recognizing status: HTTP %d", resp.StatusCode)
	}
	const maxSize = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxSize {
		return nil, errors.New("recognizing status too large")
	}
	var snapshot struct {
		OK       bool                 `json:"ok"`
		Lectures []recognizingLecture `json:"lectures"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		return nil, fmt.Errorf("recognizing status: %w", err)
	}
	if !snapshot.OK || snapshot.Lectures == nil {
		return nil, errors.New("incomplete recognizing status")
	}
	lectures := make(map[runKey]recognizingLecture, len(snapshot.Lectures))
	for _, item := range snapshot.Lectures {
		if item.LectureID <= 0 || item.Running == nil || (*item.Running && (item.InQueue == "" || item.OutQueue == "")) {
			return nil, errors.New("invalid recognizing lecture status")
		}
		runID := inputQueueRunID(item.InQueue)
		if item.RunID != "" {
			var id pgtype.UUID
			if id.Scan(item.RunID) != nil || !id.Valid || (runID != "" && item.RunID != runID) {
				return nil, errors.New("invalid recognizing run ID")
			}
			runID = item.RunID
		}
		key := runKey{item.LectureID, runID}
		if _, exists := lectures[key]; exists {
			return nil, errors.New("duplicate recognizing run")
		}
		lectures[key] = item
	}
	return lectures, nil
}

func inputQueueRunID(queue string) string {
	index := strings.LastIndexByte(queue, '.')
	if index < 0 {
		return ""
	}
	suffix := queue[index+1:]
	var id pgtype.UUID
	if id.Scan(suffix) == nil && id.Valid {
		return suffix
	}
	return ""
}

func (m *Manager) closeConsumers() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, current := range m.running {
		current.cancel()
		delete(m.running, id)
	}
}
