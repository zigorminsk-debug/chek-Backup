// Package platform wraps the few Windows specific bits the watcher needs:
// autostart registration, a single instance guard and small shell helpers.
// On other operating systems the functions degrade to no-ops so that the
// logic packages stay testable everywhere.
package platform

import (
	"os"
	"path/filepath"
	"runtime"
)

// AppName is used for the data directory, the mutex and the autostart value.
const AppName = "ChekBackup"

// DataDir returns the per-user directory that holds the configuration, the
// log and the state file. On Windows this is %APPDATA%\ChekBackup, on
// Android the private files directory of the app.
func DataDir() (string, error) {
	base, err := os.UserConfigDir()
	if runtime.GOOS == "android" {
		// Android has no HOME; the app's private files directory is
		// exported by the Fyne/gomobile runtime as FILESDIR.
		if files := os.Getenv("FILESDIR"); files != "" {
			base, err = files, nil
		}
	}
	if err != nil {
		base = os.TempDir()
	}
	dir := filepath.Join(base, AppName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// ConfigPath is the location of config.json inside the data directory.
func ConfigPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// LogPath is the location of the log file inside the data directory.
func LogPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "chek-backup.log"), nil
}

// StatePath is the location of the state file inside the data directory.
func StatePath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "state.json"), nil
}

// ReportsDir is the folder for the mail reports (CSV, JSON, TXT) inside the
// data directory: %APPDATA%\ChekBackup\reports on Windows.
func ReportsDir() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "reports")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// ClientsPath is the location of the client list (clients.json).
func ClientsPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "clients.json"), nil
}
