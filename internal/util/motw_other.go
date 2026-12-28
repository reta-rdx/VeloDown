//go:build !windows

package util

// WriteMarkOfTheWeb is a no-op on non-Windows platforms.
func WriteMarkOfTheWeb(filePath, hostURL, referrerURL string) error {
	return nil
}
