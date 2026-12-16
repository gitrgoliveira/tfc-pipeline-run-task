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

// reportTimeout limits each result report. Reports are not held to the job's
// deadline, and a job sends at most two, so this must stay short. A variable so
// tests can lower it.
var reportTimeout = 30 * time.Second

func SendPatchRequest(url string, payload []byte, authToken string) error {
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewBuffer(payload))
	if err != nil {
		return redactURLError(err)
	}

	req.Header.Set("Content-Type", "application/vnd.api+json")
	req.Header.Set("Authorization", "Bearer "+authToken)

	resp, err := httpClient.Do(req)
	if err != nil {
		return redactURLError(err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp, "result report", "see TFC's response in this log, then queue a new run in TFC"); err != nil {
		// The body says why TFC rejected the report
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		log.Printf("TFC response: %s", body)
		return err
	}
	return nil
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
