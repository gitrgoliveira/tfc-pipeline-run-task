package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// safeName matches values that can be used as part of a directory name.
var safeName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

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
		return fmt.Errorf("ERROR when calculating hash %q", err.Error())
	}
	// if it doesn't, return 400 Bad Request
	if !matches {
		message := fmt.Sprintf("File %q does not match the checksum", filename)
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

	// Add the job to the queue
	jobQueue <- job

	return nil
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
		http.Error(w, err.Error(), http.StatusBadRequest)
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
	// Start the job processor in a separate goroutine
	go processJobs()

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			if os.Getenv(hmacKeyEnv) == "" {
				log.Fatalf("%s must be set to the run task HMAC key", hmacKeyEnv)
			}

			// Define the HTTP handler function
			http.HandleFunc("/", LocalHandleRequest)

			// Start the server on port 80
			log.Println("Server listening on port 80...")

			log.Fatal(newServer(":80").ListenAndServe())
		}
	}
}

func processJobs() {
	for job := range jobQueue {
		processJob(job)
	}
}

func processJob(job Job) {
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

	// A new directory for every job, readable only by this user: it holds the access token
	workspace, err := os.MkdirTemp("", payload.RunID+"-"+payload.Stage+"-*")
	if err != nil {
		fail("Could not create the job workspace", err)
		return
	}
	defer os.RemoveAll(workspace)

	ctx, cancel := context.WithDeadline(context.Background(), job.Deadline)
	defer cancel()

	if payload.ConfigurationVersionDownloadURL != "" {
		err := rt.DownloadConfigVersion(ctx, payload.ConfigurationVersionDownloadURL, payload.AccessToken, workspace)
		if err != nil {
			// Never run the scripts against a missing or partial configuration.
			fail("Could not download the configuration", err)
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
			fail("Could not download the plan", err)
			return
		}
	}

	// Run the bash script
	results, err := RunCommands(ctx, workspace, job.Path, job.Payload)
	if err != nil {
		fail("Could not run the script", err)
		return
	}

	errorFound := false

	// Check if any result is failed
	for _, outcome := range results {
		if outcome.Attributes.Tags.Status != nil {
			for _, tag := range outcome.Attributes.Tags.Status {
				if tag.Level == "error" {
					log.Println("Found at least one result with an error tag")
					errorFound = true
					break
				}
			}
			if errorFound {
				break
			}
		}

	}
	var finalPayload rt.RunTaskResult
	if errorFound {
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
