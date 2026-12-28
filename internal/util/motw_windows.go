//go:build windows

package util

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// WriteMarkOfTheWeb writes the Windows NTFS Zone.Identifier Alternate Data Stream
// (ZoneId=3, Internet Zone) so SmartScreen and Office Protected View recognize downloaded files.
func WriteMarkOfTheWeb(filePath, hostURL, referrerURL string) error {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil
	}
	st, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return filepath.WalkDir(filePath, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			_ = writeZoneIdentifierFile(p, hostURL, referrerURL)
			return nil
		})
	}
	return writeZoneIdentifierFile(filePath, hostURL, referrerURL)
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
	// Best-effort: non-NTFS volumes (FAT32/exFAT) do not support ADS.
	return os.WriteFile(filePath+":Zone.Identifier", []byte(sb.String()), 0o644)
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
