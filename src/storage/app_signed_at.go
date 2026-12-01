package storage

import (
	"os"
	"time"
)

// LastSignedTime is independent of the app directory's modification time, which
// also changes for edits and queued signing jobs. Existing installations can use
// their signed IPA's timestamp without a read changing any files.
func LastSignedTime(a App) (time.Time, error) {
	if installOnly, _ := a.GetString(AppInstallOnly); installOnly == "true" {
		return time.Time{}, nil
	}
	value, err := a.GetString(AppSignedAt)
	if err == nil {
		if completed, parseErr := time.Parse(time.RFC3339Nano, value); parseErr == nil && !completed.IsZero() {
			return completed.UTC(), nil
		}
	} else if !os.IsNotExist(err) {
		return time.Time{}, err
	}
	info, err := a.Stat(AppSignedFile)
	if os.IsNotExist(err) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime().UTC(), nil
}

// PreserveLastSignedTime migrates legacy history before a re-sign removes the
// completed IPA. A failed or queued attempt must not become a completion date.
func PreserveLastSignedTime(a App) error {
	completed, err := LastSignedTime(a)
	if err != nil || completed.IsZero() {
		return err
	}
	return a.SetString(AppSignedAt, completed.Format(time.RFC3339Nano))
}
