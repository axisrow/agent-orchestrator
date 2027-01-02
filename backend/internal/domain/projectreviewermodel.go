package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

var (
	// ErrReviewerConfigStale reports that the exact saved config no longer matches.
	ErrReviewerConfigStale = errors.New("project reviewer configuration revision changed")
	// ErrReviewerConfigTarget reports an absent or ambiguous explicit reviewer.
	ErrReviewerConfigTarget = errors.New("reviewer harness is absent or ambiguous")
	// ErrReviewerConfigInherited reports an unavailable matching inherited reviewer.
	ErrReviewerConfigInherited = errors.New("no matching inherited reviewer is configured")
	// ErrReviewerModelInvalid reports invalid model-operation syntax.
	ErrReviewerModelInvalid = errors.New("invalid reviewer harness or model")
)

// ReviewerModelConfigRevision is an opaque optimistic guard for the complete
// saved typed project config. Never log the input configuration.
func (c ProjectConfig) ReviewerModelConfigRevision() (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// InheritedReviewerModel is a model-only override bound to the existing reviewer harness.
type InheritedReviewerModel struct {
	Harness ReviewerHarness `json:"harness"`
	Model   string          `json:"model"`
}

// ValidateReviewerModelValue checks model and harness syntax without a provider call.
func ValidateReviewerModelValue(harness ReviewerHarness, model string) error {
	if !harness.IsKnown() || model == "" || len(model) > 256 || strings.TrimSpace(model) != model ||
		strings.IndexFunc(model, unicode.IsControl) >= 0 {
		return ErrReviewerModelInvalid
	}
	return nil
}

// ValidateReviewerModelMutation validates a set request without calling a provider.
func ValidateReviewerModelMutation(harness ReviewerHarness, model, expectedRevision string) error {
	return ValidateReviewerModelOperation(harness, model, expectedRevision, false)
}

// ValidateReviewerModelOperation admits exactly one set or explicit clear operation.
func ValidateReviewerModelOperation(harness ReviewerHarness, model, expectedRevision string, clearOverride bool) error {
	if clearOverride {
		if !harness.IsKnown() || model != "" {
			return ErrReviewerModelInvalid
		}
	} else if err := ValidateReviewerModelValue(harness, model); err != nil {
		return err
	}
	b, err := hex.DecodeString(expectedRevision)
	if err != nil || len(b) != sha256.Size || hex.EncodeToString(b) != expectedRevision {
		return ErrReviewerModelInvalid
	}
	return nil
}

// WithReviewerModel changes only a selected reviewer model. A default worker
// reviewer remains inherited; the model override is harness-bound, and no
// explicit reviewer, effort, provider or permissions are added.
func (c ProjectConfig) WithReviewerModel(harness ReviewerHarness, model, expectedRevision string) (ProjectConfig, error) {
	if err := ValidateReviewerModelMutation(harness, model, expectedRevision); err != nil {
		return ProjectConfig{}, err
	}
	revision, err := c.ReviewerModelConfigRevision()
	if err != nil {
		return ProjectConfig{}, err
	}
	if revision != expectedRevision {
		return ProjectConfig{}, ErrReviewerConfigStale
	}
	if len(c.Reviewers) == 0 {
		inherited, _ := c.DefaultWorkerReviewer()
		if inherited == "" || inherited != harness {
			return ProjectConfig{}, ErrReviewerConfigInherited
		}
		next := c
		next.InheritedReviewerModel = &InheritedReviewerModel{Harness: harness, Model: model}
		if err := next.Validate(); err != nil {
			return ProjectConfig{}, err
		}
		return next, nil
	}
	next := c
	next.Reviewers = append([]ReviewerConfig(nil), c.Reviewers...)
	index := -1
	for i, reviewer := range next.Reviewers {
		if reviewer.Harness != harness {
			continue
		}
		if index >= 0 {
			return ProjectConfig{}, ErrReviewerConfigTarget
		}
		index = i
	}
	// Native review selection uses the first configured reviewer. Refuse an
	// ineffective non-default target rather than silently changing the list.
	if index != 0 {
		return ProjectConfig{}, ErrReviewerConfigTarget
	}
	next.Reviewers[index].AgentConfig.Model = model
	if err := next.Validate(); err != nil {
		return ProjectConfig{}, err
	}
	return next, nil
}

// WithoutInheritedReviewerModel removes only an existing matching inherited
// override. An explicit reviewer (or a changed harness) cannot be cleared here.
func (c ProjectConfig) WithoutInheritedReviewerModel(harness ReviewerHarness, expectedRevision string) (ProjectConfig, error) {
	if err := ValidateReviewerModelOperation(harness, "", expectedRevision, true); err != nil {
		return ProjectConfig{}, err
	}
	revision, err := c.ReviewerModelConfigRevision()
	if err != nil {
		return ProjectConfig{}, err
	}
	if revision != expectedRevision {
		return ProjectConfig{}, ErrReviewerConfigStale
	}
	inherited, _ := c.DefaultWorkerReviewer()
	if len(c.Reviewers) != 0 || inherited != harness || c.InheritedReviewerModel == nil || c.InheritedReviewerModel.Harness != harness {
		return ProjectConfig{}, ErrReviewerConfigInherited
	}
	next := c
	next.InheritedReviewerModel = nil
	if err := next.Validate(); err != nil {
		return ProjectConfig{}, err
	}
	return next, nil
}
