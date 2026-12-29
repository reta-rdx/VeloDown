//go:build windows

package util

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// WriteMarkOfTheWeb writes the Windows NTFS Zone.Identifier Alternate Data Stream
// (ZoneId=3, Internet Zone) so SmartScreen and Office Protected View recognize downloaded files.
// Never follows symlinks or NTFS directory junctions (os.ModeIrregular) and handles read-only regular files.
func WriteMarkOfTheWeb(filePath, hostURL, referrerURL string) error {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil
	}
	absPath, err := filepath.Abs(filepath.Clean(filePath))
	if err != nil {
		return err
	}
	st, err := os.Lstat(absPath)
	if err != nil {
		return err
	}
	if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil
	}
	if st.IsDir() {
		return filepath.WalkDir(absPath, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			_ = writeZoneIdentifierFile(p, hostURL, referrerURL)
			return nil
		})
	}
	if !st.Mode().IsRegular() {
		return nil
	}
	return writeZoneIdentifierFile(absPath, hostURL, referrerURL)
}

func writeZoneIdentifierFile(filePath, hostURL, referrerURL string) error {
	var sb strings.Builder
	sb.WriteString("[ZoneTransfer]\r\nZoneId=3\r\n")
	if ref := sanitizeZoneURL(referrerURL); ref != "" {
		sb.WriteString("ReferrerUrl=")
		sb.WriteString(ref)
		sb.WriteString("\r\n")
	}
	if host := sanitizeZoneURL(hostURL); host != "" {
		sb.WriteString("HostUrl=")
		sb.WriteString(host)
		sb.WriteString("\r\n")
	}
	payload := []byte(sb.String())
	adsPath := filePath + ":Zone.Identifier"
	err := os.WriteFile(adsPath, payload, 0o644)
	if err != nil && errors.Is(err, os.ErrPermission) {
		if st, serr := os.Lstat(filePath); serr == nil && st.Mode().IsRegular() && st.Mode()&0o200 == 0 {
			origMode := st.Mode()
			if os.Chmod(filePath, origMode|0o200) == nil {
				err = os.WriteFile(adsPath, payload, 0o644)
				_ = os.Chmod(filePath, origMode)
			}
		}
	}
	return err
}

func sanitizeZoneURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	// Strip credentials, query parameters, and fragments before writing to NTFS metadata.
	clean := &url.URL{
		Scheme: scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	return clean.String()
}
