package domain

// CreatedPRClaim is a received PR creation receipt awaiting ownership reconciliation.
// It does not authorize creating a PR or transferring an active owner's PR.
type CreatedPRClaim struct {
	SessionID SessionID
	URL       string
}
