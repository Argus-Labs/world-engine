package telemetry

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/denisbrodbeck/machineid"
	"github.com/posthog/posthog-go"

	"github.com/argus-labs/world-engine/cli/internal/logger"
)

const (
	PostInstallationEvent = "World CLI Installation"
	RunningEvent          = "World CLI Running"
	storeDirName          = ".worldcli"
	timestampFile         = "last_logged_time"
)

var (
	//nolint:gochecknoglobals // Serializes global PostHog telemetry state
	posthogMu sync.Mutex
	//nolint:gochecknoglobals // Global PostHog client for telemetry across the application
	posthogClient posthog.Client
	//nolint:gochecknoglobals // Global flag to track if PostHog has been initialized
	posthogInitialized bool
	//nolint:gochecknoglobals // Global timestamp for rate limiting telemetry events
	lastLoggedTime time.Time
	//nolint:gochecknoglobals // Path to persist lastLoggedTime after a successful daily RunningEvent
	timestampFilePath string
)

// PosthogInit initializes PostHog telemetry and loads the last daily timestamp.
// The timestamp file is updated only after a daily RunningEvent is successfully enqueued.
func PosthogInit(posthogAPIKey string) {
	if posthogAPIKey == "" {
		return
	}

	posthogMu.Lock()
	defer posthogMu.Unlock()

	if posthogInitialized && posthogClient != nil {
		if err := posthogClient.Close(); err != nil {
			logger.Slog().Warn("cannot close previous posthog client", "error", err)
		}
	}

	posthogClient = posthog.New(posthogAPIKey)
	posthogInitialized = true
	timestampFilePath = ""
	lastLoggedTime = time.Time{}

	filePath, err := ensureTimestampFilePath()
	if err != nil {
		logger.Slog().Warn("cannot prepare telemetry state directory", "error", err)
		return
	}

	timestampFilePath = filePath

	lastTime, err := readLastLoggedTime(filePath)
	if err != nil {
		logger.Slog().Warn("cannot get last logged time", "error", err)
	}

	lastLoggedTime = lastTime
}

// ensureTimestampFilePath creates and tightens ~/.worldcli (0700) and returns the timestamp path.
func ensureTimestampFilePath() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	dir := filepath.Join(homeDir, storeDirName)

	info, err := os.Stat(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	} else if !info.IsDir() {
		return "", fmt.Errorf("cannot create store directory: a file with the same name %s already exists", dir)
	}

	// 0700: preserve tight permissions in case legacy installs still hold credentials here.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// MkdirAll leaves an existing directory's mode alone, so older 0755 installs need tightening explicitly.
	// #nosec G302 -- a directory needs its execute bit; 0700 is the tightest usable mode.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}

	return filepath.Join(dir, timestampFile), nil
}

func readLastLoggedTime(filePath string) (time.Time, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, nil
		}

		return time.Time{}, err
	}

	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return time.Time{}, nil
	}

	return time.Parse(time.DateOnly, raw)
}

func isSameDay(time1, time2 time.Time) bool {
	return time1.Year() == time2.Year() &&
		time1.Month() == time2.Month() &&
		time1.Day() == time2.Day()
}

func PosthogCaptureEvent(event string, properties map[string]any) {
	posthogMu.Lock()
	defer posthogMu.Unlock()

	if !posthogInitialized {
		return
	}

	now := time.Now()
	if event == RunningEvent && isSameDay(lastLoggedTime, now) {
		return // skip duplicate daily RunningEvent
	}

	machineID, err := machineid.ProtectedID("world-cli")
	if err != nil {
		logger.Slog().Warn("cannot get machine id", "error", err)
		return
	}

	err = posthogClient.Enqueue(posthog.Capture{
		DistinctId: machineID,
		Timestamp:  now,
		Event:      event,
		Properties: properties,
	})
	if err != nil {
		logger.Slog().Warn("cannot capture event", "event", event, "error", err)
		return
	}

	if event == RunningEvent {
		lastLoggedTime = now
		if timestampFilePath != "" {
			if err := os.WriteFile(timestampFilePath, []byte(now.Format(time.DateOnly)), 0o600); err != nil {
				logger.Slog().Warn("cannot update last logged time", "error", err)
			}
		}
	}
}

func PosthogClose() {
	posthogMu.Lock()
	defer posthogMu.Unlock()

	if posthogInitialized {
		if err := posthogClient.Close(); err != nil {
			logger.Slog().Warn("cannot close posthog client", "error", err)
		}

		posthogClient = nil
		posthogInitialized = false
	}
}
