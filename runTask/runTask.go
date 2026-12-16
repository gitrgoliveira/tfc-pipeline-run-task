package runTask

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// httpClient makes every call to TFC. Its timeout stops a hung connection from
// blocking the job queue, and leaves time to fetch a large configuration.
var httpClient = &http.Client{Timeout: 5 * time.Minute}

// downloadTarGz downloads a tar.gz file from the specified URL and extracts its contents.
//
// It takes a URL as a parameter and returns an error if any error occurs during the download or extraction process.
// The function creates a temporary file to store the downloaded tar.gz file, sends a GET request to download the file,
// copies the response body to the temporary file, opens the downloaded tar.gz file for reading, creates a reader for
// the gzip file, and extracts files from the tar archive. It returns nil if the process is successful.
func DownloadConfigVersion(url, token, folder string) error {
	// Create a new HTTP request with the provided URL
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	// Add the token to the request header
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/vnd.api+json")

	// Send the request
	resp, err := httpClient.Do(req)

	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Check if the response status code is 200 OK
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("request failed with status code: %d", resp.StatusCode)
	}

	// Create a temporary file to store the downloaded tar.gz file
	tarFile, err := os.CreateTemp("", "config-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tarFile.Name())
	defer tarFile.Close()

	// Copy the response body to the temporary file
	_, err = io.Copy(tarFile, resp.Body)
	if err != nil {
		return err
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

	// Extract files from the tar archive
	for {
		header, err := tarReader.Next()
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}

		// Reject entries that would be written outside the destination
		if !filepath.IsLocal(header.Name) {
			return fmt.Errorf("unsafe path in archive: %s", header.Name)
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

		case tar.TypeReg:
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

		case tar.TypeSymlink:
			links = append(links, header)

		default:
			return fmt.Errorf("unsupported file type: %v in %s", header.Typeflag, header.Name)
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
			return fmt.Errorf("unsafe link in archive: %s -> %s", header.Name, header.Linkname)
		}
		if err := os.Symlink(header.Linkname, filepath.Join(destination, header.Name)); err != nil {
			return err
		}
	}

	return nil
}

func DownloadPlan(url string, authToken string, filePath string) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+authToken)

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Check if the response status code is 200 OK
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("request failed with status code: %d", resp.StatusCode)
	}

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
