package domain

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

type HeadWorker struct {
	HeadSHA    string `json:"headSha"`
	SessionID  string `json:"sessionId"`
	ThroughSeq int64  `json:"throughSeq"`
}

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

type UsageModel struct {
	SessionID string `json:"sessionId"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
}

type PassportReview struct {
	Source      string `json:"source"`
	ID          string `json:"id"`
	Reviewer    string `json:"reviewer"`
	TargetSHA   string `json:"targetSha"`
	State       string `json:"state"`
	Verdict     string `json:"verdict"`
	MatchesHead bool   `json:"matchesHead"`
}
