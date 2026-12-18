package runTask

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// HostEnv names the environment variable that sets the one host the service
// downloads from and reports to. It defaults to HCP Terraform; set it for
// Terraform Enterprise.
const HostEnv = "TFC_RUN_TASK_HOST"

const defaultHost = "app.terraform.io"

// ResolveURL accepts an empty URL, or an https URL on the Terraform host, and
// returns it rebuilt on the host from the environment: only the path and query
// come from the request. The access token goes to these URLs, so a request cannot
// choose another host. The error leaves out the URL, which can be signed.
func ResolveURL(field, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	host := os.Getenv(HostEnv)
	if host == "" {
		host = defaultHost
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, host) {
		return "", fmt.Errorf("ERROR: %s must be an https URL on %s: set %s to use another host", field, host, HostEnv)
	}
	checked := url.URL{Scheme: "https", Host: host, Path: u.Path, RawPath: u.RawPath, RawQuery: u.RawQuery}
	return checked.String(), nil
}

// CheckURL reports whether ResolveURL accepts raw.
func CheckURL(field, raw string) error {
	_, err := ResolveURL(field, raw)
	return err
}
