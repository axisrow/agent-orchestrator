package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// PRPassport reads one consistent snapshot even when an SCM refresh or a
// settings switch races the report. Usage is frozen at each head, never inferred for an individual run.
func (s *Store) PRPassport(ctx context.Context, url string, number int) (domain.PRPassport, bool, error) {
	var p domain.PRPassport
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.qr.WithTx(tx)
	row, err := q.GetPRByURLOrAlias(ctx, url)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && row.Number != int64(number)) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	pr := prRowFromGen(row)
	p = domain.PRPassport{URL: pr.URL, HeadSHA: pr.HeadSHA, Merged: pr.Merged,
		MergeActor: "unknown", OwnerAuthorization: "unknown", BackendModel: "unknown",
		Associations: []domain.HeadWorker{}, Configurations: []domain.WorkerConfig{},
		SessionUsage: []domain.UsageModel{}, Reviews: []domain.PassportReview{}}
	if pr.Merged {
		p.MergeCommitSHA = pr.MergeCommitSHA
		actor, err := q.PassportMergeActor(ctx, gen.PassportMergeActorParams{PRURL: pr.URL, HeadSha: strings.ToLower(pr.HeadSHA)})
		if err == nil {
			if actor = strings.TrimSpace(actor); actor != "" {
				p.MergeActor = actor
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return p, false, err
		}
	}
	heads, err := q.ListPassportHeads(ctx, pr.URL)
	if err != nil {
		return p, false, err
	}
	for _, h := range heads {
		p.Associations = append(p.Associations, domain.HeadWorker{SessionID: h.SessionID, HeadSHA: h.HeadSha, ThroughSeq: h.ThroughSeq})
		var usage []domain.UsageModel
		if err := json.Unmarshal([]byte(h.UsageJson), &usage); err != nil {
			return p, false, err
		}
		for _, u := range usage {
			u.SessionID = h.SessionID
			u.HeadSHA = h.HeadSha
			p.SessionUsage = append(p.SessionUsage, u)
		}
	}
	events, err := q.ListPassportEvents(ctx, pr.URL)
	if err != nil {
		return p, false, err
	}
	for _, e := range events {
		p.Configurations = append(p.Configurations, domain.WorkerConfig{
			Seq:            e.Seq,
			SessionID:      e.SessionID,
			RunID:          e.RunID,
			TaskID:         e.TaskID,
			TurnID:         e.TurnID,
			Harness:        e.Harness,
			RequestedModel: e.RequestedModel,
			Effort:         e.Effort,
			RouteHost:      e.RouteHost,
			RouteModel:     e.RouteModel,
		})
	}
	reviews, err := q.ListPassportReviews(ctx, pr.URL)
	if err != nil {
		return p, false, err
	}
	for _, r := range reviews {
		p.Reviews = append(p.Reviews, domain.PassportReview{Source: "scm", ID: r.ReviewID, Reviewer: r.Author, TargetSHA: r.TargetSha, State: r.State})
	}
	runs, err := q.ListPassportAOReviews(ctx, pr.URL)
	if err != nil {
		return p, false, err
	}
	for _, r := range runs {
		p.Reviews = append(p.Reviews, domain.PassportReview{
			Source:    "ao",
			ID:        r.ID,
			Reviewer:  string(r.Harness),
			TargetSHA: r.TargetSha,
			State:     string(r.Status),
			Verdict:   string(r.Verdict),
		})
	}
	return p, true, nil
}
