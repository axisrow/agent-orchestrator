package scmwebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const (
	fixtureSecret = "synthetic-webhook-secret"
	fixtureID     = "9a7b424c-2aa2-4c84-989a-30f825c31e57"
	shaA          = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB          = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func signed(event, body, secret string) Headers {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return Headers{Delivery: []string{fixtureID}, Event: []string{event}, Signature: []string{"sha256=" + hex.EncodeToString(mac.Sum(nil))}}
}

func TestVerifyRejectsUnknownOrAmbiguousIngress(t *testing.T) {
	body := `{"repository":{"id":42},"sha":"` + shaA + `","description":"sensitive-fake-payload"}`
	for _, tc := range []struct {
		name, secret, body string
		repo               int64
		change             func(*Headers)
		want               error
	}{
		{"wrong secret", "wrong", body, 42, nil, ErrAuth},
		{"empty secret", "", body, 42, func(h *Headers) { *h = signed("status", body, "") }, ErrAuth},
		{"missing signature", fixtureSecret, body, 42, func(h *Headers) { h.Signature = nil }, ErrAuth},
		{"duplicate signature", fixtureSecret, body, 42, func(h *Headers) { h.Signature = append(h.Signature, h.Signature[0]) }, ErrAuth},
		{"duplicate ID", fixtureSecret, body, 42, func(h *Headers) { h.Delivery = append(h.Delivery, fixtureID) }, ErrInvalid},
		{"duplicate event", fixtureSecret, body, 42, func(h *Headers) { h.Event = append(h.Event, "push") }, ErrInvalid},
		{"bad ID", fixtureSecret, body, 42, func(h *Headers) { h.Delivery = []string{"not-an-id"} }, ErrInvalid},
		{"tampered raw body", fixtureSecret, body + " ", 42, func(h *Headers) { *h = signed("status", body, fixtureSecret) }, ErrAuth},
		{"foreign repository", fixtureSecret, body, 43, nil, ErrScope},
		{"missing repository", fixtureSecret, `{"sha":"` + shaA + `"}`, 42, nil, ErrInvalid},
		{"zero repository", fixtureSecret, body, 0, nil, ErrInvalid},
		{"malformed JSON", fixtureSecret, "{", 42, nil, ErrInvalid},
		{"oversize", fixtureSecret, strings.Repeat("x", MaxBodyBytes+1), 42, nil, ErrInvalid},
		{"unknown event", fixtureSecret, body, 42, func(h *Headers) { h.Event = []string{"issue_comment"} }, ErrUnsupported},
		{"changed event shape", fixtureSecret, body, 42, func(h *Headers) { h.Event = []string{"check_run"} }, ErrInvalid},
		{"bad SHA", fixtureSecret, `{"repository":{"id":42},"sha":"malicious"}`, 42, nil, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := signed("status", tc.body, fixtureSecret)
			if tc.change != nil {
				tc.change(&h)
			}
			r, err := Verify(tc.secret, tc.repo, h, []byte(tc.body))
			if !errors.Is(err, tc.want) || !reflect.DeepEqual(r, Receipt{}) {
				t.Fatalf("receipt=%+v err=%v want=%v", r, err, tc.want)
			}
			if strings.Contains(err.Error(), "sensitive-fake-payload") {
				t.Fatal("raw payload leaked")
			}
		})
	}
}

func TestVerifiedTargets(t *testing.T) {
	tracked := []TrackedPullRequest{
		{RepositoryID: 42, Number: 1, HeadSHA: shaA, HeadRepositoryID: 42, HeadRef: "work", BaseRef: "main"},
		{RepositoryID: 42, Number: 2, HeadSHA: shaA, HeadRepositoryID: 43, HeadRef: "work", BaseRef: "main"},
		{RepositoryID: 42, Number: 3, HeadSHA: shaB, HeadRepositoryID: 42, HeadRef: "other", BaseRef: "release"},
		{RepositoryID: 43, Number: 4, HeadSHA: shaA, HeadRepositoryID: 43, HeadRef: "work", BaseRef: "main"},
		{RepositoryID: 42, Number: 5, HeadSHA: shaB, HeadRepositoryID: 42, HeadRef: "other", BaseRef: "release"},
	}
	for _, tc := range []struct {
		name, event, body string
		want              []int
		err               error
	}{
		{"explicit PR", "pull_request_review", `{"repository":{"id":42},"pull_request":{"number":3,"base":{"repo":{"id":42}}}}`, []int{3}, nil},
		{"foreign PR", "pull_request", `{"repository":{"id":42},"pull_request":{"number":3,"base":{"repo":{"id":43}}}}`, nil, ErrScope},
		{"all check run matches", "check_run", `{"repository":{"id":42},"check_run":{"head_sha":"` + shaA + `","pull_requests":[{"number":3,"base":{"repo":{"id":42}}},{"number":5,"base":{"repo":{"id":42}}},{"number":5,"base":{"repo":{"id":42}}},{"number":4,"base":{"repo":{"id":43}}}]}}`, []int{1, 2, 3, 5}, nil},
		{"empty check list", "check_suite", `{"repository":{"id":42},"check_suite":{"head_sha":"` + shaA + `","pull_requests":[]}}`, []int{1, 2}, nil},
		{"foreign check number not adopted", "check_run", `{"repository":{"id":42},"check_run":{"head_sha":"` + shaA + `","pull_requests":[{"number":3,"base":{"repo":{"id":43}}}]}}`, []int{1, 2}, nil},
		{"malformed check entry", "check_run", `{"repository":{"id":42},"check_run":{"head_sha":"` + shaA + `","pull_requests":[{"number":3}]}}`, nil, ErrInvalid},
		{"status all exact heads", "status", `{"repository":{"id":42},"sha":"` + shaA + `","state":"success"}`, []int{1, 2}, nil},
		{"push base", "push", `{"repository":{"id":42},"ref":"refs/heads/main"}`, []int{1, 2}, nil},
		{"push own head not fork", "push", `{"repository":{"id":42},"ref":"refs/heads/work"}`, []int{1}, nil},
		{"other branch", "push", `{"repository":{"id":42},"ref":"refs/heads/unknown"}`, nil, nil},
		{"tag", "push", `{"repository":{"id":42},"ref":"refs/tags/main"}`, nil, ErrUnsupported},
		{"untracked", "pull_request", `{"repository":{"id":42},"pull_request":{"number":99,"base":{"repo":{"id":42}}}}`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Verify(fixtureSecret, 42, signed(tc.event, tc.body, fixtureSecret), []byte(tc.body))
			if !errors.Is(err, tc.err) {
				t.Fatalf("err=%v want=%v", err, tc.err)
			}
			if tc.err != nil {
				return
			}
			got := Targets(r, tracked)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("targets=%v want=%v", got, tc.want)
			}
		})
	}
}

// fixtureInbox models the atomic store contract only. This is intentionally
// not a test of SQLite durability, migrations, crash recovery or leases.
type fixtureInbox struct {
	mu      sync.Mutex
	records map[string]Receipt
	err     error
	calls   int
}

func (s *fixtureInbox) Persist(_ context.Context, r Receipt) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return false, s.err
	}
	if old, ok := s.records[r.DeliveryID]; ok {
		if old.RepositoryID != r.RepositoryID || old.Event != r.Event || old.BodySHA256 != r.BodySHA256 {
			return false, ErrConflict
		}
		return false, nil
	}
	s.records[r.DeliveryID] = r
	return true, nil
}

func TestReceiveOnlyAcknowledgesPersistedReceipt(t *testing.T) {
	ctx := context.Background()
	body := `{"repository":{"id":42},"sha":"` + shaA + `"}`
	h := signed("status", body, fixtureSecret)
	s := &fixtureInbox{records: map[string]Receipt{}, err: errors.New("commit failed")}
	got, err := Receive(ctx, s, fixtureSecret, 42, h, []byte(body))
	if got != NotAcknowledged || err == nil || len(s.records) != 0 {
		t.Fatalf("got=%v err=%v records=%v", got, err, s.records)
	}
	s.err = nil
	got, err = Receive(ctx, s, fixtureSecret, 42, h, []byte(body))
	if got != Accepted || err != nil || len(s.records) != 1 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	h.Delivery = []string{strings.ToUpper(fixtureID)}
	got, err = Receive(ctx, s, fixtureSecret, 42, h, []byte(body))
	if got != Duplicate || err != nil || len(s.records) != 1 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	changed := `{"repository":{"id":42},"sha":"` + shaB + `"}`
	got, err = Receive(ctx, s, fixtureSecret, 42, signed("status", changed, fixtureSecret), []byte(changed))
	if got != NotAcknowledged || !errors.Is(err, ErrConflict) || len(s.records) != 1 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	calls := s.calls
	got, err = Receive(ctx, s, "wrong", 42, h, []byte(body))
	if got != NotAcknowledged || !errors.Is(err, ErrAuth) || s.calls != calls {
		t.Fatalf("got=%v err=%v calls=%v", got, err, s.calls)
	}
}

func TestReceiveConcurrentDuplicateUsesOneAtomicInsert(t *testing.T) {
	s := &fixtureInbox{records: map[string]Receipt{}}
	body := `{"repository":{"id":42},"sha":"` + shaA + `"}`
	h := signed("status", body, fixtureSecret)
	const n = 8
	results := make(chan Admission, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := Receive(context.Background(), s, fixtureSecret, 42, h, []byte(body))
			if err != nil {
				t.Errorf("receive: %v", err)
			}
			results <- a
		}()
	}
	wg.Wait()
	close(results)
	count := map[Admission]int{}
	for a := range results {
		count[a]++
	}
	if count[Accepted] != 1 || count[Duplicate] != n-1 || len(s.records) != 1 {
		t.Fatalf("admissions=%v", count)
	}
}
