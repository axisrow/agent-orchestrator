package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

// Keep the shared client on the existing daemon DTOs. This is not a queue,
// dispatcher, worker authorization or a new spawn path.
type batchClient struct {
	post func(context.Context, string, any, any) error
	get  func(context.Context, string, any) error
}

// Only batch calls refuse redirects: a 307/308 can replay the plan body.
func batchNoRedirectClient(original *http.Client) *http.Client {
	client := *original
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

const maxBatchPlanBytes = 16 << 20

type batchItemReceipt struct {
	ID                   string `json:"id"`
	SpawnClientRequestID string `json:"spawnClientRequestId"`
	Status               string `json:"status"`
	SessionID            string `json:"sessionId,omitempty"`
	AttemptCount         int64  `json:"attemptCount"`
	DiagnosticAvailable  bool   `json:"diagnosticAvailable,omitempty"`
}

type batchReceipt struct {
	BatchID        string             `json:"batchId"`
	Pending        int64              `json:"pending"`
	Claimed        int64              `json:"claimed"`
	Done           int64              `json:"done"`
	Failed         int64              `json:"failed"`
	Unknown        int64              `json:"unknown"`
	SessionsLinked int64              `json:"sessionsLinked"`
	Items          []batchItemReceipt `json:"items,omitempty"`
	Exceptions     []batchItemReceipt `json:"exceptions,omitempty"`
}

func stableBatchIdentity(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, unicode.IsControl)
}

func batchPathID(s string) bool {
	return stableBatchIdentity(s) && s != "." && s != ".." && !strings.ContainsAny(s, "/\\%?#")
}

// Reject duplicate object keys before the ordinary Go decoder processes
// case-folded aliases or overwrites an earlier stable identifier.
func batchUniqueJSON(d *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("batch plan nesting too deep")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			// All existing DTO field names are ASCII. Reject Unicode aliases
			// before encoding/json can accept them through SimpleFold.
			if !ok || strings.ContainsFunc(name, func(r rune) bool { return r > unicode.MaxASCII }) || seen[strings.ToLower(name)] {
				return errors.New("duplicate batch plan field")
			}
			seen[strings.ToLower(name)] = true
			if err := batchUniqueJSON(d, depth+1); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	case json.Delim('['):
		for d.More() {
			if err := batchUniqueJSON(d, depth+1); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	default:
		return nil
	}
}

func readBatchPlan(in io.Reader) (controllers.EnqueueBatchRequest, error) {
	var plan controllers.EnqueueBatchRequest
	raw, err := io.ReadAll(io.LimitReader(in, maxBatchPlanBytes+1))
	if err != nil || len(raw) > maxBatchPlanBytes || !utf8.Valid(raw) {
		return plan, errors.New("batch plan unreadable or exceeds the 16 MiB UTF-8 limit")
	}
	tokens := json.NewDecoder(bytes.NewReader(raw))
	tokens.UseNumber()
	if err := batchUniqueJSON(tokens, 0); err != nil {
		return plan, errors.New("batch plan must be one valid JSON document without duplicate fields")
	}
	if _, err := tokens.Token(); !errors.Is(err, io.EOF) {
		return plan, errors.New("batch plan must contain exactly one JSON document")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		// Never echo input data, unknown keys or decoder details into usage
		// telemetry. The current API has no name, model or effort fields.
		return controllers.EnqueueBatchRequest{}, errors.New("invalid or unsupported batch plan fields; name, model and effort are not supported by this daemon API")
	}
	if err := validateBatchPlan(plan); err != nil {
		return controllers.EnqueueBatchRequest{}, err
	}
	return plan, nil
}

func validateBatchPlan(plan controllers.EnqueueBatchRequest) error {
	if !stableBatchIdentity(plan.ProjectID) || plan.BatchID != "" && !batchPathID(plan.BatchID) || len(plan.Items) == 0 {
		return errors.New("batch plan requires projectId, items and a valid optional batchId")
	}
	requests, ids := map[string]bool{}, map[string]bool{}
	for i, item := range plan.Items {
		if !stableBatchIdentity(item.SpawnClientRequestID) || requests[item.SpawnClientRequestID] ||
			item.ID != "" && (!stableBatchIdentity(item.ID) || ids[item.ID]) ||
			item.Prompt == "" || utf8.RuneCountInString(item.Prompt) > 16384 {
			return fmt.Errorf("invalid item %d: require unique stable spawnClientRequestId, optional unique id and nonempty prompt of at most 16384 characters", i+1)
		}
		requests[item.SpawnClientRequestID] = true
		if item.ID != "" {
			ids[item.ID] = true
		}
	}
	return nil
}

// The daemon may already have committed a POST when its response was lost.
// Never auto-retry or expose arbitrary response text (which may contain
// prompt, provider or shell diagnostics). Retrying the identical request IDs
// explicitly is the existing server-side idempotency contract.
func batchCallError(err error, submitting bool) error {
	var apiErr apiResponseError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusRequestTimeout {
		if !submitting && apiErr.StatusCode == http.StatusNotFound {
			return errors.New("batch not found")
		}
		return fmt.Errorf("daemon refused batch request (HTTP %d)", apiErr.StatusCode)
	}
	if submitting {
		return errors.New("batch submission outcome unknown; check status or retry the identical plan with the same request IDs")
	}
	return errors.New("batch status unavailable; no state inferred")
}

func (c batchClient) submit(ctx context.Context, plan controllers.EnqueueBatchRequest) (batchReceipt, error) {
	if err := validateBatchPlan(plan); err != nil {
		return batchReceipt{}, err
	}
	var resp controllers.BatchIntakeResponse
	if err := c.post(ctx, "batches", plan, &resp); err != nil {
		return batchReceipt{}, batchCallError(err, true)
	}
	wanted := make(map[string]string, len(plan.Items))
	for _, item := range plan.Items {
		wanted[item.SpawnClientRequestID] = item.ID
	}
	if plan.BatchID != "" && resp.BatchID != plan.BatchID || len(resp.Items) != len(wanted) {
		return batchReceipt{}, batchCallError(errors.New("ambiguous response"), true)
	}
	for _, item := range resp.Items {
		id, ok := wanted[item.SpawnClientRequestID]
		if !ok || id != "" && item.ID != id {
			return batchReceipt{}, batchCallError(errors.New("ambiguous response"), true)
		}
		delete(wanted, item.SpawnClientRequestID)
	}
	if len(wanted) != 0 {
		return batchReceipt{}, batchCallError(errors.New("ambiguous response"), true)
	}
	report, err := summarizeBatch(resp, true)
	if err != nil {
		return batchReceipt{}, batchCallError(err, true)
	}
	return report, nil
}

func (c batchClient) status(ctx context.Context, batchID string, all bool) (batchReceipt, error) {
	if !batchPathID(batchID) {
		return batchReceipt{}, errors.New("invalid batch ID")
	}
	var resp controllers.BatchIntakeResponse
	if err := c.get(ctx, "batches/"+url.PathEscape(batchID), &resp); err != nil {
		return batchReceipt{}, batchCallError(err, false)
	}
	if resp.BatchID != batchID {
		return batchReceipt{}, batchCallError(errors.New("ambiguous response"), false)
	}
	report, err := summarizeBatch(resp, all)
	if err != nil {
		return batchReceipt{}, batchCallError(err, false)
	}
	return report, nil
}

func summarizeBatch(resp controllers.BatchIntakeResponse, all bool) (batchReceipt, error) {
	if !batchPathID(resp.BatchID) || len(resp.Items) == 0 {
		return batchReceipt{}, errors.New("missing durable batch receipt")
	}
	seenIDs, seenRequests := map[string]bool{}, map[string]bool{}
	report := batchReceipt{BatchID: resp.BatchID}
	var pending, claimed, done, failed int64
	for _, item := range resp.Items {
		if item.BatchID != resp.BatchID || !stableBatchIdentity(item.ID) || !stableBatchIdentity(item.SpawnClientRequestID) ||
			seenIDs[item.ID] || seenRequests[item.SpawnClientRequestID] || item.AttemptCount < 0 ||
			item.SessionID != "" && !stableBatchIdentity(item.SessionID) {
			return batchReceipt{}, errors.New("ambiguous batch receipt")
		}
		seenIDs[item.ID], seenRequests[item.SpawnClientRequestID] = true, true
		row := batchItemReceipt{ID: item.ID, SpawnClientRequestID: item.SpawnClientRequestID, Status: item.Status,
			SessionID: item.SessionID, AttemptCount: item.AttemptCount, DiagnosticAvailable: item.ErrorMessage != ""}
		exception := row.DiagnosticAvailable
		switch item.Status {
		case "pending":
			pending++
			report.Pending++
			// A pending row can retain a link from an earlier attempt.
			// It is not proof the current attempt started.
			exception = exception || row.SessionID != ""
		case "claimed":
			claimed++
			report.Claimed++
			if row.SessionID != "" {
				report.SessionsLinked++
			} else {
				exception = true
			}
		case "done":
			done++
			if row.SessionID == "" {
				row.Status = "unknown"
				report.Unknown++
				exception = true
			} else {
				report.Done++
				report.SessionsLinked++
			}
		case "failed":
			failed++
			report.Failed++
			exception = true
		default:
			row.Status = "unknown"
			report.Unknown++
			exception = true
		}
		if all {
			report.Items = append(report.Items, row)
		}
		if exception {
			report.Exceptions = append(report.Exceptions, row)
		}
	}
	// The daemon derives these four totals from its returned rows. A
	// future/unknown status is not a successful or finished item.
	if resp.Pending != pending || resp.Claimed != claimed || resp.Done != done || resp.Failed != failed {
		return batchReceipt{}, errors.New("inconsistent batch rollup")
	}
	return report, nil
}
