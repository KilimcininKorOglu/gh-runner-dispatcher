// Package webhook verifies GitHub webhook deliveries and turns a queued
// workflow_job into a Job the dispatcher can serve.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// Job is a queued workflow job that asked for one of the dispatcher's labels.
type Job struct {
	ID             int64
	RunID          int64
	InstallationID int64
	Repo           string // owner/name
	Owner          string
	Label          string
}

// Verify checks the X-Hub-Signature-256 header ("sha256=<hex>") against the
// HMAC-SHA256 of body under secret, in constant time.
func Verify(secret, body []byte, header string) bool {
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(secret) == 0 {
		return false
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

type payload struct {
	Action      string `json:"action"`
	WorkflowJob struct {
		ID     int64    `json:"id"`
		RunID  int64    `json:"run_id"`
		Labels []string `json:"labels"`
	} `json:"workflow_job"`
	Repository struct {
		FullName string `json:"full_name"`
		Owner    struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

// Parse decodes a delivery. ok is false for anything but a queued workflow_job.
func Parse(event string, body []byte) (job Job, labels []string, ok bool, err error) {
	if event != "workflow_job" {
		return Job{}, nil, false, nil
	}
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return Job{}, nil, false, fmt.Errorf("decode workflow_job: %w", err)
	}
	if p.Action != "queued" {
		return Job{}, nil, false, nil
	}
	job = Job{
		ID:             p.WorkflowJob.ID,
		RunID:          p.WorkflowJob.RunID,
		InstallationID: p.Installation.ID,
		Repo:           p.Repository.FullName,
		Owner:          p.Repository.Owner.Login,
	}
	return job, p.WorkflowJob.Labels, true, nil
}

// MatchLabel returns the served label when labels holds exactly that one label.
// A job that also asks for other labels (self-hosted, an OS, a size) is not
// served, because the runner would not carry them.
func MatchLabel(labels []string, served map[string]string) (string, bool) {
	if len(labels) != 1 {
		return "", false
	}
	if _, ok := served[labels[0]]; !ok {
		return "", false
	}
	return labels[0], true
}
