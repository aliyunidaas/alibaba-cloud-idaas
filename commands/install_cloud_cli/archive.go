package install_cloud_cli

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aliyunidaas/alibaba-cloud-idaas/utils"
)

const (
	maxDownload      = 1 << 30
	maxZIPExtraction = 2 * maxDownload
)

func download(ctx context.Context, url, destination string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("installer downloads require HTTPS")
	}
	client, err := utils.BuildVerifiedHTTPClient(installerTimeout)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
			return fmt.Errorf("unexpected download redirect to %s", req.URL.Host)
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	if resp.ContentLength > maxDownload {
		return fmt.Errorf("download exceeds %d bytes", maxDownload)
	}
	_, err = writeFile(destination, 0600, resp.Body, maxDownload)
	return err
}

func extractAliyunTar(archive, destination string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	reader := tar.NewReader(gzipReader)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return fmt.Errorf("archive does not contain aliyun")
		}
		if err != nil {
			return err
		}
		if strings.TrimPrefix(header.Name, "./") == "aliyun" && header.Typeflag == tar.TypeReg {
			_, err = writeFile(destination, 0700, reader, maxDownload)
			return err
		}
	}
}

// Extract AWS's installer tree or just the Alibaba Cloud CLI executable.
func extractZIP(archive, directory, only string, limit int64) error {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer reader.Close()
	remaining := limit
	found := false
	for _, entry := range reader.File {
		name := strings.TrimPrefix(entry.Name, "./")
		if only != "" && name != only {
			continue
		}
		if name == "" && entry.FileInfo().IsDir() {
			continue
		}
		rel, err := filepath.Localize(strings.TrimSuffix(name, "/"))
		if err != nil || strings.Contains(name, "\\") {
			return fmt.Errorf("invalid archive path %q", entry.Name)
		}
		path := filepath.Join(directory, rel)
		mode := entry.Mode()
		if mode.IsDir() {
			if err := os.MkdirAll(path, 0700); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() || entry.UncompressedSize64 > uint64(remaining) {
			return fmt.Errorf("unsupported archive entry or size: %q", entry.Name)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		data, err := entry.Open()
		if err != nil {
			return err
		}
		written, err := writeFile(path, 0600|mode.Perm()&0100, data, remaining)
		data.Close()
		if err != nil {
			return err
		}
		remaining -= written
		found = true
	}
	if !found {
		return fmt.Errorf("archive has no matching executable files")
	}
	return nil
}

func writeFile(path string, mode os.FileMode, reader io.Reader, limit int64) (int64, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(file, io.LimitReader(reader, limit))
	if err == nil && n == limit {
		// Check for overflow and let archive readers validate EOF without writing more bytes.
		var extra [1]byte
		if _, readErr := io.ReadFull(reader, extra[:]); readErr == nil {
			err = fmt.Errorf("file exceeds %d bytes", limit)
		} else if readErr != io.EOF {
			err = readErr
		}
	}
	closeErr := file.Close()
	if err != nil {
		return n, err
	}
	return n, closeErr
}
