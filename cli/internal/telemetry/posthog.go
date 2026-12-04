package telemetry

import (
	"io"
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

// posthogClientAPI is the subset of posthog.Client this package depends on:
// queueing a message and closing the client. Narrowing to it lets tests inject
// a fake instead of the real in-memory + HTTP client.
type posthogClientAPI interface {
	posthog.EnqueueClient
	io.Closer
}

var (
	//nolint:gochecknoglobals // Global PostHog client for telemetry across the application
	posthogClient posthogClientAPI
	//nolint:gochecknoglobals // Global flag to track if PostHog has been initialized
	posthogInitialized bool
	//nolint:gochecknoglobals // Global timestamp for rate limiting telemetry events
	lastLoggedTime time.Time
)

// PosthogInit initializes PostHog telemetry and loads the daily dedupe timestamp.
func PosthogInit(posthogAPIKey string) {
	if posthogAPIKey == "" {
		return
	}
	// ShutdownTimeout bounds Close so kong's early-exit paths (--help,
	// --version, parse errors) can't block indefinitely on a dropped-packet
	// network: posthog.New leaves it at 0 (wait indefinitely). Normal commands
	// already pay this cost on the deferred close; help/version are the ones
	// people script, so a short deadline keeps them snappy.
	c, err := posthog.NewWithConfig(posthogAPIKey, posthog.Config{
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		log.Err(err).Msg("Cannot init posthog client")
		return
	}

	posthogInitWithClient(c)
}

// posthogInitWithClient binds the PostHog client and loads the daily dedupe
// timestamp. It deliberately does NOT stamp the dedupe file: the stamp is
// written only after a Running event is queued (see PosthogCaptureEvent), so
// a path that never captures the event does not consume the day's quota.
// Previously PosthogInit stamped "today" unconditionally, so any invocation
// that exited before flushing (kong's --help/--version/parse-error [os.Exit], a
// crash, or the post-installation path that never captures Running) silently
// suppressed the Running event for the rest of the day.
func posthogInitWithClient(c posthogClientAPI) {
	posthogClient = c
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

	now := time.Now()
	if event == RunningEvent && isSameDay(lastLoggedTime, now) {
		return // skip duplicate daily RunningEvent
	}

	machineID, err := machineid.ProtectedID("world-cli")
	if err != nil {
		log.Err(err).Msg("Cannot get machine id")
		return
	}

	err = posthogClient.Enqueue(posthog.Capture{
		DistinctId: machineID,
		Timestamp:  now,
		Event:      event,
		Properties: properties,
	})
	if err != nil {
		log.Err(err).Msg("Cannot capture event")
		return
	}

	// Stamp the daily dedupe file only after the Running event has been
	// enqueued, so the day's quota is consumed by a capture that actually
	// queued an event rather than at init. Only the Running event is deduped,
	// so non-daily events (e.g. PostInstallationEvent) never stamp the file.
	if event == RunningEvent {
		lastLoggedTime = now

		filePath, err := ensureTimestampFilePath()
		if err != nil {
			log.Err(err).Msg("Cannot update last logged time")
			return
		}

		if err := os.WriteFile(filePath, []byte(now.Format(time.DateOnly)), 0o600); err != nil {
			log.Err(err).Msg("Cannot update last logged time")
		}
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
