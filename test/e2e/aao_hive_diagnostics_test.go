//go:build osde2e

package osde2etests

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	aav1alpha1 "github.com/openshift/aws-account-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Offline tests for the failure-diagnostics helpers in aao_hive_tests.go. They cover pure
// functions only, so they need no cluster and no AWS access. They carry the osde2e build
// tag because the code they cover does; run them with:
//
//	go test ./test/e2e -tags=osde2e -run TestClaim

// freeFormMarker stands in for the controller-supplied text that must never be logged.
const freeFormMarker = "FREE-FORM-CONTROLLER-TEXT-MUST-NOT-APPEAR"

var testClaimKey = client.ObjectKey{Namespace: "aao-e2e-abc123", Name: "aao-e2e-fake-abc123"}

// fieldMap converts logr key/value pairs into a map.
func fieldMap(t *testing.T, fields []any) map[string]any {
	t.Helper()

	if len(fields)%2 != 0 {
		t.Fatalf("expected key/value pairs, got %d entries", len(fields))
	}
	values := make(map[string]any, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		key, ok := fields[i].(string)
		if !ok {
			t.Fatalf("field key at index %d is not a string: %v", i, fields[i])
		}
		values[key] = fields[i+1]
	}
	return values
}

func TestClaimPollStatsDistinguishReadErrorsFromEmptyState(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		record          func(*claimPollStats)
		readErrors      int
		emptyStateReads int
		lastOutcome     string
		lastState       string
	}{
		{name: "no reads", record: func(*claimPollStats) {}, lastOutcome: pollOutcomeNone},
		{
			name:        "only read errors",
			record:      func(s *claimPollStats) { s.recordReadError(); s.recordReadError() },
			readErrors:  2,
			lastOutcome: pollOutcomeReadError,
		},
		{
			name:            "genuinely empty status",
			record:          func(s *claimPollStats) { s.recordState(""); s.recordState("") },
			emptyStateReads: 2,
			lastOutcome:     pollOutcomeState,
		},
		{
			name:        "error then pending",
			record:      func(s *claimPollStats) { s.recordReadError(); s.recordState(aav1alpha1.ClaimStatusPending) },
			readErrors:  1,
			lastOutcome: pollOutcomeState,
			lastState:   string(aav1alpha1.ClaimStatusPending),
		},
		{
			name:        "pending then error",
			record:      func(s *claimPollStats) { s.recordState(aav1alpha1.ClaimStatusPending); s.recordReadError() },
			readErrors:  1,
			lastOutcome: pollOutcomeReadError,
			lastState:   string(aav1alpha1.ClaimStatusPending),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			poll := claimPollStats{}
			tc.record(&poll)

			values := fieldMap(t, claimSnapshotFields(testClaimKey, nil, errors.New(freeFormMarker), poll))
			want := map[string]any{
				"pollReadErrors":        tc.readErrors,
				"pollEmptyStateReads":   tc.emptyStateReads,
				"pollLastOutcome":       tc.lastOutcome,
				"pollLastObservedState": tc.lastState,
			}
			for key, expected := range want {
				if values[key] != expected {
					t.Errorf("field %q: expected %v, got %v", key, expected, values[key])
				}
			}
		})
	}
}

func TestSafeClaimState(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		state aav1alpha1.ClaimStatus
		want  string
	}{
		{name: "empty", state: "", want: ""},
		{name: "pending", state: aav1alpha1.ClaimStatusPending, want: string(aav1alpha1.ClaimStatusPending)},
		{name: "ready", state: aav1alpha1.ClaimStatusReady, want: string(aav1alpha1.ClaimStatusReady)},
		{name: "error", state: aav1alpha1.ClaimStatusError, want: string(aav1alpha1.ClaimStatusError)},
		{name: "unexpected value", state: aav1alpha1.ClaimStatus(freeFormMarker), want: "Other"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := safeClaimState(tc.state); got != tc.want {
				t.Errorf("expected %q, got %q", tc.want, got)
			}
		})
	}
}

func TestClaimConditionPairsAreBounded(t *testing.T) {
	t.Parallel()

	conditions := make([]aav1alpha1.AccountClaimCondition, maxDiagnosticConditions+3)
	for i := range conditions {
		conditions[i] = aav1alpha1.AccountClaimCondition{
			Type:   aav1alpha1.AccountClaimConditionType(fmt.Sprintf("Condition%d", i)),
			Status: corev1.ConditionTrue,
		}
	}

	if got := len(claimConditionPairs(conditions, maxDiagnosticConditions)); got != maxDiagnosticConditions {
		t.Errorf("expected pairs capped at %d, got %d", maxDiagnosticConditions, got)
	}
	if got := claimConditionPairs(conditions, 0); len(got) != 0 {
		t.Errorf("expected no pairs for a zero limit, got %v", got)
	}
	if got := claimConditionPairs(conditions, -1); len(got) != 0 {
		t.Errorf("expected no pairs for a negative limit, got %v", got)
	}
	if got := claimConditionPairs(nil, maxDiagnosticConditions); len(got) != 0 {
		t.Errorf("expected no pairs for no conditions, got %v", got)
	}
}

func TestClaimConditionPairsAllowlistTypeAndStatus(t *testing.T) {
	t.Parallel()

	conditions := []aav1alpha1.AccountClaimCondition{
		{Type: aav1alpha1.AccountClaimed, Status: corev1.ConditionTrue},
		{
			Type:   aav1alpha1.AccountClaimConditionType(freeFormMarker),
			Status: corev1.ConditionStatus(freeFormMarker),
		},
	}

	pairs := claimConditionPairs(conditions, maxDiagnosticConditions)
	want := []string{
		fmt.Sprintf("%s=%s", aav1alpha1.AccountClaimed, corev1.ConditionTrue),
		"Other=Other",
	}
	if len(pairs) != len(want) {
		t.Fatalf("expected %d pairs, got %v", len(want), pairs)
	}
	for i := range want {
		if pairs[i] != want[i] {
			t.Errorf("pair %d: expected %q, got %q", i, want[i], pairs[i])
		}
	}
	if rendered := strings.Join(pairs, ","); strings.Contains(rendered, freeFormMarker) {
		t.Errorf("condition pairs leaked free-form text: %s", rendered)
	}
}

func TestClaimSnapshotFieldsOmitSpecAndMessages(t *testing.T) {
	t.Parallel()

	claim := &aav1alpha1.AccountClaim{
		ObjectMeta: metav1.ObjectMeta{Name: testClaimKey.Name, Namespace: testClaimKey.Namespace},
		Spec: aav1alpha1.AccountClaimSpec{
			STSRoleARN:    freeFormMarker,
			BYOCSecretRef: aav1alpha1.SecretRef{Name: freeFormMarker, Namespace: freeFormMarker},
		},
		Status: aav1alpha1.AccountClaimStatus{
			State: aav1alpha1.ClaimStatusError,
			Conditions: []aav1alpha1.AccountClaimCondition{{
				Type:    aav1alpha1.InvalidAccountClaim,
				Status:  corev1.ConditionTrue,
				Reason:  freeFormMarker,
				Message: freeFormMarker,
			}},
		},
	}

	fields := claimSnapshotFields(testClaimKey, claim, nil, claimPollStats{})
	values := fieldMap(t, fields)

	allowed := map[string]bool{
		"claimNamespace": true, "claimName": true, "pollReadErrors": true,
		"pollEmptyStateReads": true, "pollLastOutcome": true, "pollLastObservedState": true,
		"claimFound": true, "claimState": true, "claimConditionCount": true, "claimConditions": true,
	}
	for key := range allowed {
		if _, present := values[key]; !present {
			t.Errorf("missing diagnostic field %q", key)
		}
	}
	for key := range values {
		if !allowed[key] {
			t.Errorf("unexpected diagnostic field %q", key)
		}
	}

	if values["claimNamespace"] != testClaimKey.Namespace || values["claimName"] != testClaimKey.Name {
		t.Errorf("snapshot did not record the synthetic claim key: %v", values)
	}
	if values["claimFound"] != true {
		t.Errorf("expected claimFound true, got %v", values["claimFound"])
	}
	if values["claimState"] != string(aav1alpha1.ClaimStatusError) {
		t.Errorf("unexpected claim state %v", values["claimState"])
	}
	if values["claimConditionCount"] != 1 {
		t.Errorf("expected 1 condition, got %v", values["claimConditionCount"])
	}
	wantPair := fmt.Sprintf("%s=%s", aav1alpha1.InvalidAccountClaim, corev1.ConditionTrue)
	if pairs, ok := values["claimConditions"].([]string); !ok || len(pairs) != 1 || pairs[0] != wantPair {
		t.Errorf("unexpected condition pairs %v", values["claimConditions"])
	}
	if rendered := fmt.Sprintf("%+v", fields); strings.Contains(rendered, freeFormMarker) {
		t.Errorf("snapshot leaked spec or free-form text: %s", rendered)
	}
}

func TestClaimSnapshotFieldsOnReadFailure(t *testing.T) {
	t.Parallel()

	fields := claimSnapshotFields(testClaimKey, nil, errors.New(freeFormMarker), claimPollStats{})
	values := fieldMap(t, fields)

	if values["claimFound"] != false {
		t.Errorf("expected claimFound false, got %v", values["claimFound"])
	}
	for _, key := range []string{"claimState", "claimConditionCount", "claimConditions"} {
		if _, present := values[key]; present {
			t.Errorf("field %q should be absent when the claim could not be read", key)
		}
	}
	if rendered := fmt.Sprintf("%+v", fields); strings.Contains(rendered, freeFormMarker) {
		t.Errorf("snapshot leaked the read error: %s", rendered)
	}
}
