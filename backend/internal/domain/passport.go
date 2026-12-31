package domain

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// PRPassport separates daemon associations and settings from provider evidence.
// Neither a usage record nor a requested model authenticates the backend.
type PRPassport struct {
	URL                string           `json:"url"`
	HeadSHA            string           `json:"headSha"`
	Associations       []HeadWorker     `json:"associations"`
	Configurations     []WorkerConfig   `json:"configurations"`
	SessionUsage       []UsageModel     `json:"sessionUsage"`
	BackendModel       string           `json:"backendModel"`
	Reviews            []PassportReview `json:"reviews"`
	Merged             bool             `json:"merged"`
	MergeCommitSHA     string           `json:"mergeCommitSha"`
	MergeActor         string           `json:"mergeActor"`
	OwnerAuthorization string           `json:"ownerAuthorization"`
}

// HeadWorker records the first observation of a worker on a PR head.
type HeadWorker struct {
	HeadSHA    string `json:"headSha"`
	SessionID  string `json:"sessionId"`
	ThroughSeq int64  `json:"throughSeq"`
}

// WorkerConfig is a daemon snapshot at launch, configuration change or turn start.
type WorkerConfig struct {
	Seq            int64  `json:"seq"`
	SessionID      string `json:"sessionId"`
	RunID          string `json:"runId"`
	TurnID         string `json:"turnId"`
	TaskID         string `json:"taskId"`
	Harness        string `json:"harness"`
	RequestedModel string `json:"requestedModel"`
	Effort         string `json:"effort"`
	RouteHost      string `json:"routeHost"`
	RouteModel     string `json:"routeModel"`
}

// UsageModel is native session usage known when a worker was first associated with HeadSHA.
type UsageModel struct {
	HeadSHA   string `json:"headSha"`
	SessionID string `json:"sessionId"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
}

// PassportReview keeps provider and AO review identities separate.
type PassportReview struct {
	Source      string `json:"source"`
	ID          string `json:"id"`
	Reviewer    string `json:"reviewer"`
	TargetSHA   string `json:"targetSha"`
	State       string `json:"state"`
	Verdict     string `json:"verdict"`
	MatchesHead bool   `json:"matchesHead"`
}

// PassportSummary is the allowlist for sharing a head-bound passport.
type PassportSummary struct {
	Number  int    `json:"number"`
	HeadSHA string `json:"headSha"`
	Workers int    `json:"associatedWorkers"`
	Digest  string `json:"reportSha256"`
}

// Summary identifies the local snapshot without publishing private fields.
func (p PRPassport) Summary(number int) (PassportSummary, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return PassportSummary{}, err
	}
	summary := PassportSummary{Number: number, HeadSHA: strings.ToLower(p.HeadSHA), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
	for _, a := range p.Associations {
		if strings.EqualFold(a.HeadSHA, p.HeadSHA) {
			summary.Workers++
		}
	}
	return summary, nil
}
