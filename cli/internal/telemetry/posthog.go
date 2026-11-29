package telemetry

import (
	"os"
	"path/filepath"
	"time"

	"github.com/denisbrodbeck/machineid"
	"github.com/posthog/posthog-go"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog/log"
)

const (
	PostInstallationEvent = "World CLI Installation"
	RunningEvent          = "World CLI Running"
	storeDirName          = ".worldcli"
	timestampFile         = "last_logged_time"
)

var (
	//nolint:gochecknoglobals // Global PostHog client for telemetry across the application
	posthogClient posthog.Client
	//nolint:gochecknoglobals // Global flag to track if PostHog has been initialized
	posthogInitialized bool
	//nolint:gochecknoglobals // Global timestamp for rate limiting telemetry events
	lastLoggedTime time.Time
)

// PosthogInit initializes PostHog telemetry and updates the daily timestamp file.
func PosthogInit(posthogAPIKey string) {
	if posthogAPIKey == "" {
		return
	}

	posthogClient = posthog.New(posthogAPIKey)
	posthogInitialized = true

	filePath, err := ensureTimestampFilePath()
	if err != nil {
		log.Err(err).Msg("Cannot prepare telemetry state directory")
		return
	}

	lastTime, err := readLastLoggedTime(filePath)
	if err != nil {
		log.Err(err).Msg("Cannot get last logged time")
	}

	lastLoggedTime = lastTime

	if err := os.WriteFile(filePath, []byte(time.Now().Format(time.DateOnly)), 0o600); err != nil {
		log.Err(err).Msg("Cannot update last logged time")
	}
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
		if !os.IsNotExist(err) {
			return "", err
		}
	} else if !info.IsDir() {
		return "", eris.Errorf("cannot create store directory: a file with the same name %s already exists", dir)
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
		if os.IsNotExist(err) {
			return time.Time{}, nil
		}

		return time.Time{}, err
	}

	return time.Parse(time.DateOnly, string(data))
}

func isSameDay(time1, time2 time.Time) bool {
	return time1.Year() == time2.Year() &&
		time1.Month() == time2.Month() &&
		time1.Day() == time2.Day()
}

func PosthogCaptureEvent(event string, properties map[string]any) {
	if !posthogInitialized {
		return
	}

	if event == RunningEvent && isSameDay(lastLoggedTime, time.Now()) {
		return // skip duplicate daily RunningEvent
	}

	machineID, err := machineid.ProtectedID("world-cli")
	if err != nil {
		log.Err(err).Msg("Cannot get machine id")
		return
	}

	err = posthogClient.Enqueue(posthog.Capture{
		DistinctId: machineID,
		Timestamp:  time.Now(),
		Event:      event,
		Properties: properties,
	})
	if err != nil {
		log.Err(err).Msg("Cannot capture event")
	}
}

func PosthogClose() {
	if posthogInitialized {
		err := posthogClient.Close()
		if err != nil {
			log.Err(err).Msg("Cannot close posthog client")
		}

		posthogInitialized = false
	}
}
