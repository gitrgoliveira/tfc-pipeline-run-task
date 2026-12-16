package runTask

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// httpClient makes every call to TFC. Its timeout stops a hung connection from
// blocking the job queue, and leaves time to fetch a large configuration.
var httpClient = &http.Client{Timeout: 5 * time.Minute}

// Limits on a downloaded configuration archive, so a compressed bomb cannot
// fill the temp disk. Variables so tests can lower them.
var (
	maxArchiveBytes   int64 = 100 << 20
	maxExtractedBytes int64 = 1 << 30
	maxArchiveEntries       = 100_000
)

// checkStatus rejects any answer but 200 OK. The error names the host only,
// never the path or query, because TFC URLs can be signed.
func checkStatus(resp *http.Response, request, nextStep string) error {
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s failed: %s answered %s, %s", request, resp.Request.URL.Host, resp.Status, nextStep)
	}
	return nil
}

// redactURLError cuts the URL in a *url.Error down to its host, as checkStatus
// does: TFC URLs can be signed, and the error text prints the whole URL.
func redactURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		u, parseErr := url.Parse(urlErr.URL)
		urlErr.URL = ""
		if parseErr == nil {
			urlErr.URL = u.Host
		}
	}
	return err
}

// getWithToken sends a GET request with a bearer token. The caller closes the
// body of the response it gets back.
func getWithToken(ctx context.Context, url, token, request string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, redactURLError(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/vnd.api+json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, redactURLError(err)
	}
	if err := checkStatus(resp, request, "queue a new run in TFC to get a fresh token and URL"); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// DownloadConfigVersion downloads a tar.gz configuration archive and extracts it into folder.
func DownloadConfigVersion(ctx context.Context, url, token, folder string) error {
	resp, err := getWithToken(ctx, url, token, "configuration download")
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Create a temporary file to store the downloaded tar.gz file
	tarFile, err := os.CreateTemp("", "config-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tarFile.Name())
	defer tarFile.Close()

	// Copy the response body to the temporary file, up to maxArchiveBytes
	written, err := io.Copy(tarFile, io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return err
	}
	if written > maxArchiveBytes {
		return fmt.Errorf("configuration archive exceeds maximum download size of %d bytes", maxArchiveBytes)
	}

	// Close the temporary file
	err = tarFile.Close()
	if err != nil {
		return err
	}
	log.Println("download OK")

	err = extractTarGz(tarFile.Name(), folder)
	if err != nil {
		return err
	}
	log.Println("File extracted OK")

	return nil
}

func extractTarGz(tarGzFile, destination string) error {
	// Open the tar.gz file for reading
	file, err := os.Open(tarGzFile)
	if err != nil {
		return err
	}
	defer file.Close()

	// Create a gzip reader for the file
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzipReader.Close()

	// Create a tar reader for the gzip reader
	tarReader := tar.NewReader(gzipReader)

	// Symlinks are made last, so no file or directory is written through one
	var links []*tar.Header
	entries := 0
	var extractedBytes int64

	// Extract files from the tar archive
	for {
		header, err := tarReader.Next()
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}

		entries++
		if entries > maxArchiveEntries {
			return fmt.Errorf("configuration archive exceeds maximum entry count of %d", maxArchiveEntries)
		}

		// `git archive` writes one. It holds no file, and its name can be any path
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		// Reject entries that would be written outside the destination
		if !filepath.IsLocal(header.Name) {
			return fmt.Errorf("unsafe path in archive: %q", header.Name)
		}

		// Extract the file to the specified destination
		target := filepath.Join(destination, header.Name)

		// Check the type of entry
		switch header.Typeflag {
		case tar.TypeDir:
			// Create directory if it doesn't exist
			err = os.MkdirAll(target, os.ModePerm)
			if err != nil {
				return err
			}

		case tar.TypeReg, tar.TypeGNUSparse:
			// header.Size is all the entry can yield, sparse holes included
			if header.Size > maxExtractedBytes-extractedBytes {
				return fmt.Errorf("configuration archive exceeds maximum extracted size of %d bytes", maxExtractedBytes)
			}
			extractedBytes += header.Size

			// Create the file and copy contents
			err = os.MkdirAll(filepath.Dir(target), os.ModePerm)
			if err != nil {
				return err
			}

			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, header.FileInfo().Mode().Perm())
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tarReader); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}

		case tar.TypeLink:
			// A hard link names an earlier entry. There is no symlink to go
			// through yet, so a local name stays inside the destination
			if !filepath.IsLocal(header.Linkname) {
				return fmt.Errorf("unsafe link in archive: %q -> %q", header.Name, header.Linkname)
			}
			err = os.MkdirAll(filepath.Dir(target), os.ModePerm)
			if err != nil {
				return err
			}
			err = os.Link(filepath.Join(destination, header.Linkname), target)
			if err != nil {
				return err
			}

		case tar.TypeSymlink:
			links = append(links, header)

		default:
			return fmt.Errorf("unsupported file type: %v in %q", header.Typeflag, header.Name)
		}
	}

	return extractSymlinks(links, destination)
}

// safeLinkTarget reports whether a symlink in dir with this target stays inside
// the destination. ".." may only lead the target, where it climbs real
// directories: after a name, the OS follows that name first, which may be
// another link, so the text of the path no longer says where it ends up.
func safeLinkTarget(dir, target string) bool {
	if target == "" || filepath.IsAbs(target) {
		return false
	}
	named := false
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if named {
				return false
			}
		default:
			named = true
		}
	}
	return filepath.IsLocal(filepath.Join(dir, target))
}

// extractSymlinks creates the symlinks of an archive with their targets as
// written, rejecting any that could lead outside the destination, directly or
// through other links.
func extractSymlinks(links []*tar.Header, destination string) error {
	// Make every parent directory first, so no link is created through another one
	for _, header := range links {
		err := os.MkdirAll(filepath.Join(destination, filepath.Dir(header.Name)), os.ModePerm)
		if err != nil {
			return err
		}
	}

	for _, header := range links {
		if !safeLinkTarget(filepath.Dir(header.Name), header.Linkname) {
			return fmt.Errorf("unsafe link in archive: %q -> %q", header.Name, header.Linkname)
		}
		if err := os.Symlink(header.Linkname, filepath.Join(destination, header.Name)); err != nil {
			return err
		}
	}

	return nil
}

func DownloadPlan(ctx context.Context, url string, authToken string, filePath string) error {
	resp, err := getWithToken(ctx, url, authToken, "plan download")
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Create the plan file
	planFile, err := os.Create(filePath)
	if err != nil {
		return err
	}
	defer planFile.Close()

	// Copy the response body to the plan file
	_, err = io.Copy(planFile, resp.Body)
	if err != nil {
		return err
	}

	return nil
}
