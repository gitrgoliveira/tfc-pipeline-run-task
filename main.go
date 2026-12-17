package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	rt "tfc-pipeline-run-task/runTask"
)

// rest of your code

type Job struct {
	Payload rt.RunTaskPayload
	Path    string
	// Deadline ends the job's downloads and scripts
	Deadline time.Time
}

// Queue to store the jobs (JSON payloads)
var jobQueue = make(chan Job, 200)

// errQueueFull is returned when the job queue cannot take another job.
var errQueueFull = errors.New("job queue is full: queue a new run in TFC later")

// safeName matches values that can be used as part of a directory name.
var safeName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// hostEnv names the environment variable that sets the one host the service
// downloads from and reports to. It defaults to HCP Terraform; set it for
// Terraform Enterprise.
const hostEnv = "TFC_RUN_TASK_HOST"

const defaultHost = "app.terraform.io"

// checkTFCURL accepts an empty URL, or an https URL on the Terraform host. The
// access token goes to these URLs, so a request cannot choose another host. The
// error leaves out the URL, which can be signed.
func checkTFCURL(field, raw string) error {
	if raw == "" {
		return nil
	}
	host := os.Getenv(hostEnv)
	if host == "" {
		host = defaultHost
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, host) {
		return fmt.Errorf("ERROR: %s must be an https URL on %s: set %s to use another host", field, host, hostEnv)
	}
	return nil
}

// maxBodyBytes caps the request body, which is read before its signature can be
// checked. Run task payloads are only a few KB.
const maxBodyBytes = 1 << 20

// jobTimeout is how long a job's downloads and scripts may take, counted from
// when its request arrived, so time spent in the queue is included. The access
// token TFC sends lasts 10 minutes, and no result can be reported after that.
// This leaves time for the report: the whole job ends within about 8 minutes.
const jobTimeout = 7 * time.Minute

// isScriptPath reports whether filename stays inside the "scripts" directory.
func isScriptPath(filename string) bool {
	clean := filepath.Clean(filename)
	return filepath.IsLocal(clean) && strings.HasPrefix(clean, "scripts"+string(filepath.Separator))
}

func handlePayload(payload rt.RunTaskPayload, filename string, shasum string) error {
	log.Printf("Received filename: %q\n", filename)
	log.Printf("Received shasum: %q\n", shasum)
	// Never log the whole payload: it holds the access token. run_id and stage are
	// quoted because they are not validated yet.
	log.Printf("Received payload for run %q, stage %q\n", payload.RunID, payload.Stage)

	// Only run files under the "scripts" directory. This must happen before the
	// filesystem is touched.
	if !isScriptPath(filename) {
		return fmt.Errorf("ERROR: path must be inside `scripts`")
	}

	// RunID and Stage go into the name of the job's workspace directory
	if !safeName.MatchString(payload.RunID) || !safeName.MatchString(payload.Stage) {
		return fmt.Errorf("ERROR: invalid run_id or stage: use only letters, digits, _ and -")
	}

	for field, raw := range map[string]string{
		"configuration_version_download_url": payload.ConfigurationVersionDownloadURL,
		"plan_json_api_url":                  payload.PlanJsonAPIURL,
		"task_result_callback_url":           payload.TaskResultCallbackURL,
	} {
		if err := checkTFCURL(field, raw); err != nil {
			return err
		}
	}

	// Check if file exists
	if _, err := os.Stat(filename); os.IsNotExist(err) {
		return fmt.Errorf("ERROR: File %q does not exist", filename)
	}

	expectedHash, ok := strings.CutPrefix(shasum, "sha256:")
	if !ok || expectedHash == "" {
		return fmt.Errorf("ERROR: URL must include ?shasum=sha256:<hash of the script>")
	}

	// if it exists, check it matches the shasum256
	matches, err := FileMatchesSHA256(filename, expectedHash)
	if err != nil {
		// The path is from the request, so quote it: leave out the unquoted copy in err
		cause := err
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			cause = pathErr.Err
		}
		return fmt.Errorf("ERROR when calculating hash of %q: %v; check that the path is a readable file", filename, cause)
	}
	// if it doesn't, return 400 Bad Request
	if !matches {
		message := fmt.Sprintf("File %q does not match the checksum: set ?shasum= in the run task URL to sha256:<the script's current sha256>", filename)
		log.Println(message)
		return errors.New(message)
	}

	log.Printf("File %q exists and matches the checksum\n", filename)

	if payload.Stage == "test" {
		log.Println("Test payload received. Job will not be aded to the queue")
		return nil
	}

	// Create a new job with the payload and the path
	job := Job{
		Payload:  payload,
		Path:     filename,
		Deadline: time.Now().Add(jobTimeout),
	}

	// Add the job to the queue without blocking the HTTP handler
	select {
	case jobQueue <- job:
		return nil
	default:
		return errQueueFull
	}
}

func LocalHandleRequest(w http.ResponseWriter, r *http.Request) {

	// Check if the request method is POST
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		status := http.StatusBadRequest
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), status)
		return
	}

	// Reject requests that were not signed with the shared key
	if !validSignature([]byte(os.Getenv(hmacKeyEnv)), body, r.Header.Get(signatureHeader)) {
		message := fmt.Sprintf("invalid signature: check that the request has the %s header and that the run task HMAC key matches %s", signatureHeader, hmacKeyEnv)
		log.Println("Rejected request:", message)
		http.Error(w, message, http.StatusUnauthorized)
		return
	}

	// Parse the JSON payload
	var payload rt.RunTaskPayload
	err = json.Unmarshal(body, &payload)
	if err != nil {
		message := fmt.Sprintf("Error parsing JSON payload: %s", err.Error())
		http.Error(w, message, http.StatusBadRequest)
		log.Println(message)
		return
	}

	filename := fmt.Sprintf(".%s", r.URL.Path)
	values := r.URL.Query()
	shasum256 := values.Get("shasum")

	err = handlePayload(payload, filename, shasum256)
	if err != nil {
		log.Printf("%s", err.Error())
		status := http.StatusBadRequest
		if errors.Is(err, errQueueFull) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), status)
		return
	}

	// Respond with an HTTP 200 OK status
	okResponse(w)
}

func okResponse(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("200 OK"))
}

// newServer limits how long a client can hold a connection: the body has to be
// read before its signature can be checked.
func newServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			if os.Getenv(hmacKeyEnv) == "" {
				log.Fatalf("%s must be set to the run task HMAC key", hmacKeyEnv)
			}

			// Define the HTTP handler function
			http.HandleFunc("/", LocalHandleRequest)

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			done := make(chan struct{})
			go func() {
				defer close(done)
				processJobs(ctx)
			}()

			// Start the server on port 80
			server := newServer(":80")
			go func() {
				log.Println("Server listening on port 80...")
				if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
					log.Fatal(err)
				}
			}()

			<-ctx.Done()
			// Restore default signal handling, so a second Ctrl-C kills the process
			stop()
			log.Println("Shutting down")
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				log.Println(err.Error())
			}
			// The running job stops its commands, reports and removes its workspace
			<-done
			// Report any jobs still queued so TFC does not wait for its own timeout
			reportQueuedJobs(ctx)
		}
	}
}

// processJobs runs the queued jobs one at a time until ctx is done.
func processJobs(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case job := <-jobQueue:
			processJob(ctx, job)
		}
	}
}

// reportQueuedJobs reports every job still left in jobQueue once shutdown has
// stopped the worker and HTTP server. Because ctx is already canceled,
// processJob reports the shutdown failure without running anything.
func reportQueuedJobs(ctx context.Context) {
	for {
		select {
		case job := <-jobQueue:
			processJob(ctx, job)
		default:
			return
		}
	}
}

// hasErrorTag reports whether any command outcome carries an error status tag.
func hasErrorTag(results []rt.RunTaskOutcome) bool {
	for _, outcome := range results {
		for _, tag := range outcome.Attributes.Tags.Status {
			if tag.Level == "error" {
				return true
			}
		}
	}
	return false
}

func processJob(parent context.Context, job Job) {
	payload := job.Payload

	log.Printf("Processing %s %+v\n", payload.Stage, payload.RunID)

	// fail reports a failed run task, so TFC does not wait for a timeout. TFC gets
	// only the message; the error itself stays in the server log.
	fail := func(message string, err error) {
		log.Println(err.Error())
		if err := rt.SendError(message+", see the run task server log", payload); err != nil {
			log.Println(err.Error())
		}
	}

	// A new directory for every job, readable only by this user: it holds the access token.
	// Its name carries nothing from the request.
	workspace, err := os.MkdirTemp("", "job-*")
	if err != nil {
		fail("Could not create the job workspace", err)
		return
	}
	defer os.RemoveAll(workspace)

	ctx, cancel := context.WithDeadline(parent, job.Deadline)
	defer cancel()

	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			fail(fmt.Sprintf("The job waited in the queue past its time limit of %s (queue a new run in TFC)", jobTimeout), err)
		} else {
			fail("The run task server is shutting down", err)
		}
		return
	}

	// failDownload tells TFC when shutdown or the job's time limit stopped a
	// download, instead of blaming TFC or the network. It checks ctx.Err(), not
	// err, because the HTTP client's own timeout also matches DeadlineExceeded.
	failDownload := func(what string, err error) {
		switch ctx.Err() {
		case context.Canceled:
			fail("The run task server is shutting down, so the "+what+" download was stopped", err)
		case context.DeadlineExceeded:
			fail(fmt.Sprintf("The %s download was still running at the job's time limit of %s", what, jobTimeout), err)
		default:
			fail("Could not download the "+what, err)
		}
	}

	if payload.ConfigurationVersionDownloadURL != "" {
		err := rt.DownloadConfigVersion(ctx, payload.ConfigurationVersionDownloadURL, payload.AccessToken, workspace)
		if err != nil {
			// Never run the scripts against a missing or partial configuration.
			failDownload("configuration", err)
			return
		}
	}

	// Write the payload to a file
	jsonData, err := json.Marshal(payload)
	if err != nil {
		fail("Could not prepare the job payload", err)
		return
	}
	payloadFilePath := fmt.Sprintf("%s/payload.json", workspace)
	// The configuration archive can ship a symlink or hard link named payload.json
	if err := rt.RemoveExistingFile(payloadFilePath); err != nil {
		fail("Could not write the job payload", err)
		return
	}
	if err := os.WriteFile(payloadFilePath, jsonData, 0o600); err != nil {
		fail("Could not write the job payload", err)
		return
	}

	// Download the plan file from the url in job.Payload.PlanJsonAPIURL
	if payload.PlanJsonAPIURL == "" {
		log.Println("No plan file to download")
	} else {
		planFilePath := fmt.Sprintf("%s/plan.json", workspace)
		err = rt.DownloadPlan(ctx, payload.PlanJsonAPIURL, payload.AccessToken, planFilePath)
		if err != nil {
			failDownload("plan", err)
			return
		}
	}

	// Run each line of the script as a command, without a shell
	results, err := RunCommands(ctx, workspace, job.Path, job.Payload)
	if err != nil {
		fail("Could not run the script", err)
		return
	}

	var finalPayload rt.RunTaskResult
	if hasErrorTag(results) {
		log.Println("At least one command failed")
		// Create a failed result with the results from all commands that were run.
		finalPayload = rt.CreateFailedResult("At least one command failed", results)
	} else {
		log.Println("All commands passed")
		finalPayload = rt.CreatePassedResult("All commands passed", results)
	}

	jsonResultData, err := json.Marshal(finalPayload)
	if err != nil {
		fail("Could not prepare the task result", err)
		return
	}
	err = rt.SendPatchRequest(payload.TaskResultCallbackURL, jsonResultData, payload.AccessToken)
	if err != nil {
		fail("Could not report the task result", err)
	}
}
