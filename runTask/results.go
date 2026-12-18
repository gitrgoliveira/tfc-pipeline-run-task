package runTask

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"
)

func CreatePassedResult(message string, outcomes []RunTaskOutcome) RunTaskResult {
	result := RunTaskResult{}
	result.Data.Type = "task-results"
	result.Data.Attributes.Status = "passed"
	result.Data.Attributes.Message = message
	result.Data.Relationships = &RunTaskResultRelationships{
		Outcomes: struct {
			Data []RunTaskOutcome `json:"data"`
		}{
			Data: outcomes,
		},
	}
	return result

}
func CreateFailedResult(message string, outcomes []RunTaskOutcome) RunTaskResult {
	result := RunTaskResult{}
	result.Data.Type = "task-results"
	result.Data.Attributes.Status = "failed"
	result.Data.Attributes.Message = message
	result.Data.Relationships = &RunTaskResultRelationships{
		Outcomes: struct {
			Data []RunTaskOutcome `json:"data"`
		}{
			Data: outcomes,
		},
	}
	return result
}

// createErrorResult is a function that creates a RunTaskResult with a failed status and an error message.
// It takes a string parameter 'message' which represents the error message.
// The function returns a RunTaskResult struct.
func createErrorResult(message string) RunTaskResult {
	result := RunTaskResult{}
	result.Data.Type = "task-results"
	result.Data.Attributes.Status = "failed"
	result.Data.Attributes.Message = message

	outcome := RunTaskOutcome{}
	outcome.Type = "task-result-outcomes"
	outcome.Attributes.OutcomeID = "PIPELINE-ERROR"
	outcome.Attributes.Description = message
	outcome.Attributes.Body = message
	outcome.Attributes.Tags.Status = []RunTaskRichLabel{
		{
			Label: "Status",
			Level: "error",
		},
	}

	result.Data.Relationships = &RunTaskResultRelationships{
		Outcomes: struct {
			Data []RunTaskOutcome `json:"data"`
		}{
			Data: []RunTaskOutcome{outcome},
		},
	}

	return result
}

// maxErrorBodyBytes caps how much of a rejected TFC response is logged.
const maxErrorBodyBytes = 4 << 10

// reportTimeout limits the whole result report, including retries and pauses
// between attempts. Reports are not held to the job's deadline, and a job sends
// at most two, so this must stay short. A variable so tests can lower it.
var reportTimeout = 30 * time.Second

// reportRetryDelay is the pause between result report attempts. A variable so
// tests can lower it.
var reportRetryDelay = time.Second

// reportAttempts is how often a report is tried when the network or TFC fails.
const reportAttempts = 3

// SendPatchRequest sends a result report, trying again after a network error or a
// 5xx answer.
func SendPatchRequest(url string, payload []byte, authToken string) error {
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()

	for attempt := 1; ; attempt++ {
		retry, err := sendPatch(ctx, url, payload, authToken)
		if !retry || attempt == reportAttempts {
			return err
		}
		log.Printf("Trying the result report again after: %s", err)
		select {
		case <-time.After(reportRetryDelay):
		case <-ctx.Done():
			return err
		}
	}
}

// sendPatch makes one attempt at a report, and says whether another could succeed.
func sendPatch(ctx context.Context, url string, payload []byte, authToken string) (bool, error) {
	// Each attempt gets its share of the time, so a hung one leaves room for the next
	ctx, cancel := context.WithTimeout(ctx, reportTimeout/reportAttempts)
	defer cancel()

	target, err := ResolveURL("result report URL", url)
	if err != nil {
		return false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, target, bytes.NewReader(payload))
	if err != nil {
		return false, redactURLError(err)
	}

	req.Header.Set("Content-Type", "application/vnd.api+json")
	req.Header.Set("Authorization", "Bearer "+authToken)

	resp, err := httpClient.Do(req)
	if err != nil {
		return true, redactURLError(err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp, "result report", "see TFC's response in this log, then queue a new run in TFC"); err != nil {
		// The body says why TFC rejected the report
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		log.Printf("TFC response: %s", body)
		return resp.StatusCode >= http.StatusInternalServerError, err
	}
	return false, nil
}

func SendError(message string, payload RunTaskPayload) error {
	result := createErrorResult(message)
	jsonResultData, err := json.Marshal(result)
	if err != nil {
		return err
	}

	err = SendPatchRequest(payload.TaskResultCallbackURL, jsonResultData, payload.AccessToken)
	if err != nil {
		return err
	}
	return nil
}
