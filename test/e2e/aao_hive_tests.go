//go:build osde2e

package osde2etests

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	aav1alpha1 "github.com/openshift/aws-account-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// "AWS Account Operator Hive" validates the already-deployed, PKO-managed AAO instance on a
// live hive cluster (hivei01ue1 for int, hives02ue1 for stage). It uses the fake AccountClaim
// mode which does not create real AWS accounts, making it safe to run on shared hive clusters.
var _ = ginkgo.Describe("AWS Account Operator Hive", ginkgo.Ordered, func() {
	var (
		k8sClient     client.Client
		clientset     *kubernetes.Clientset
		testNamespace string
		claimName     string
		claimKey      client.ObjectKey
		logger        = log.Log

		// claimPoll records what the Ready poll observed, so a timeout can be attributed to
		// failed reads rather than to a status that genuinely stayed empty.
		claimPoll claimPollStats
		// claimCreated and claimFailed gate the failure-only snapshot below.
		claimCreated bool
		claimFailed  bool
	)

	const (
		operatorNamespace = "aws-account-operator"
		shortTimeout      = 5 * time.Minute
		claimTimeout      = 10 * time.Minute
	)

	ginkgo.BeforeAll(func(ctx context.Context) {
		// Reset first, so a re-run of the container cannot inherit the previous attempt's
		// diagnostics state if setup below aborts.
		claimPoll, claimCreated, claimFailed = claimPollStats{}, false, false

		log.SetLogger(ginkgo.GinkgoLogr)

		scheme := runtime.NewScheme()
		gomega.Expect(aav1alpha1.AddToScheme(scheme)).To(gomega.Succeed())
		gomega.Expect(corev1.AddToScheme(scheme)).To(gomega.Succeed())

		cfg, err := ctrl.GetConfig()
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to get kubeconfig")

		k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to create k8s client")

		clientset, err = kubernetes.NewForConfig(cfg)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to create clientset")

		runSuffix := rand.String(6)
		testNamespace = fmt.Sprintf("aao-e2e-%s", runSuffix)
		claimName = fmt.Sprintf("aao-e2e-fake-%s", runSuffix)
		claimKey = client.ObjectKey{Name: claimName, Namespace: testNamespace}

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed(), "failed to create test namespace")

		logger.Info("AAO Hive suite setup complete", "namespace", testNamespace, "claim", claimName)
	})

	ginkgo.It("aws-account-operator pod is running and healthy", func(ctx context.Context) {
		gomega.Eventually(func() bool {
			pods, err := clientset.CoreV1().Pods(operatorNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: "name=aws-account-operator",
			})
			if err != nil || len(pods.Items) == 0 {
				return false
			}
			pod := pods.Items[0]
			if pod.Status.Phase != corev1.PodRunning {
				return false
			}
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady {
					return cond.Status == corev1.ConditionTrue
				}
			}
			return false
		}, shortTimeout, 15*time.Second).Should(gomega.BeTrue(),
			"aws-account-operator pod should be running and ready")
	})

	ginkgo.It("should process a fake AccountClaim without creating a real AWS Account", func(ctx context.Context) {
		claim := &aav1alpha1.AccountClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      claimName,
				Namespace: testNamespace,
				Annotations: map[string]string{
					"managed.openshift.com/fake": "true",
				},
			},
			Spec: aav1alpha1.AccountClaimSpec{
				LegalEntity: aav1alpha1.LegalEntity{
					ID:   "111111",
					Name: claimName,
				},
				AwsCredentialSecret: aav1alpha1.SecretRef{
					Name:      "aws",
					Namespace: testNamespace,
				},
				Aws: aav1alpha1.Aws{
					Regions: []aav1alpha1.AwsRegions{{Name: "us-east-1"}},
				},
				AccountLink: "",
			},
		}
		gomega.Expect(k8sClient.Create(ctx, claim)).To(gomega.Succeed(), "failed to create fake AccountClaim")
		claimCreated = true

		// Wait for claim to become Ready. The polled value is unchanged - a failed read still
		// yields the empty state - so the retry window and the Ready assertion are untouched;
		// the recording only remembers which of the two the poll actually saw.
		gomega.Eventually(func() aav1alpha1.ClaimStatus {
			current := &aav1alpha1.AccountClaim{}
			if err := k8sClient.Get(ctx, claimKey, current); err != nil {
				claimPoll.recordReadError()
				return ""
			}
			claimPoll.recordState(current.Status.State)
			return current.Status.State
		}, claimTimeout, 15*time.Second).Should(gomega.Equal(aav1alpha1.ClaimStatusReady),
			"fake AccountClaim should reach Ready state")

		// Verify the claim has finalizers (operator is managing it)
		current := &aav1alpha1.AccountClaim{}
		gomega.Expect(k8sClient.Get(ctx, claimKey, current)).
			To(gomega.Succeed())
		gomega.Expect(current.Finalizers).NotTo(gomega.BeEmpty(),
			"fake AccountClaim should have finalizers set by the operator")

		// Verify no accountLink - fake claims should not create real Account CRs
		gomega.Expect(current.Spec.AccountLink).To(gomega.BeEmpty(),
			"fake AccountClaim should not have an accountLink (no Account CR should be created)")

		// Verify the credential secret was created in the claim namespace
		gomega.Eventually(func() error {
			_, err := clientset.CoreV1().Secrets(testNamespace).Get(ctx, "aws", metav1.GetOptions{})
			return err
		}, shortTimeout, 10*time.Second).Should(gomega.Succeed(),
			"operator should create the 'aws' credential secret in the claim namespace")

		logger.Info("Fake AccountClaim test passed", "claim", claimName, "namespace", testNamespace)
	})

	// Arm the failure-only snapshot. AfterEach runs while the claim still exists, before the
	// AfterAll below deletes it. DeferCleanup is not used: in an Ordered container its
	// callbacks run after AfterAll, by which point the claim is already gone.
	ginkgo.AfterEach(func() {
		if claimCreated && ginkgo.CurrentSpecReport().Failed() {
			claimFailed = true
		}
	})

	ginkgo.AfterAll(func(ctx context.Context) {
		// On failure only, record the claim key and its last state before cleanup removes the
		// claim, so the operator logs the CI wrapper already collects can be correlated with
		// this run. Nothing here runs on the success path.
		if claimFailed {
			logClaimFailureSnapshot(ctx, logger, k8sClient, claimKey, claimPoll)
		}

		logger.Info("Cleanup: removing fake AccountClaim and test namespace", "namespace", testNamespace)

		// Delete the AccountClaim; the operator will remove finalizers and clean up
		claim := &aav1alpha1.AccountClaim{}
		if err := k8sClient.Get(ctx, claimKey, claim); err == nil {
			if err := k8sClient.Delete(ctx, claim); err != nil && !apierrors.IsNotFound(err) {
				logger.Info("WARNING: failed to delete fake AccountClaim", "error", err)
			}
		}

		// Wait for claim to be gone (operator removes finalizers)
		gomega.Eventually(func() bool {
			err := k8sClient.Get(ctx, claimKey, &aav1alpha1.AccountClaim{})
			return apierrors.IsNotFound(err)
		}, shortTimeout, 10*time.Second).Should(gomega.BeTrue(), "fake AccountClaim should be fully deleted")

		// Delete the test namespace
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
		if err := k8sClient.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			logger.Info("WARNING: failed to delete test namespace", "error", err)
		}

		// Wait for namespace to terminate
		gomega.Eventually(func() bool {
			_, err := clientset.CoreV1().Namespaces().Get(ctx, testNamespace, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, 2*time.Minute, 5*time.Second).Should(gomega.BeTrue(),
			"test namespace should terminate")
	})
})

// Failure diagnostics for this suite's own fake AccountClaim.
//
// AfterAll deletes the claim before the CI wrapper collects the operator logs, so on failure
// nothing records what the claim looked like. The helpers below emit that record, keyed by
// the synthetic claim name so it lines up with the operator logs already collected. They are
// deliberately minimal: allowlisted state, condition type and status only, bounded in count.
// Condition Reason and Message are never emitted - the controllers populate both from error
// values - and neither are the spec, secrets, events or logs.
const (
	// diagnosticsTimeout bounds the single best-effort read. Short on purpose: the snapshot
	// must not delay cleanup.
	diagnosticsTimeout = 15 * time.Second
	// maxDiagnosticConditions bounds how many conditions are reported.
	maxDiagnosticConditions = 4
)

// Outcome of the last read the Ready poll made, distinguishing a failing read from a status
// that was successfully read and found empty.
const (
	pollOutcomeNone      = "NoReadAttempted"
	pollOutcomeReadError = "ReadError"
	pollOutcomeState     = "StateObserved"
)

// claimPollStats accumulates what the Ready poll saw. It does not change what the poll
// returns and costs no extra API calls.
type claimPollStats struct {
	readErrors      int
	emptyStateReads int
	lastOutcome     string
	lastState       aav1alpha1.ClaimStatus
}

func (s *claimPollStats) recordReadError() {
	s.readErrors++
	s.lastOutcome = pollOutcomeReadError
}

func (s *claimPollStats) recordState(state aav1alpha1.ClaimStatus) {
	if state == "" {
		s.emptyStateReads++
	}
	s.lastOutcome = pollOutcomeState
	s.lastState = state
}

// safeClaimState reports a claim state only when it is one the API defines, so an
// unexpected value cannot carry arbitrary text into the log.
func safeClaimState(state aav1alpha1.ClaimStatus) string {
	switch state {
	case "", aav1alpha1.ClaimStatusPending, aav1alpha1.ClaimStatusReady, aav1alpha1.ClaimStatusError:
		return string(state)
	default:
		return "Other"
	}
}

// safeConditionType and safeConditionStatus allowlist the two condition fields that are
// reported. The CRD stores both as unconstrained strings, so an unexpected value is named
// "Other" rather than echoed.
func safeConditionType(conditionType aav1alpha1.AccountClaimConditionType) string {
	switch conditionType {
	case aav1alpha1.AccountClaimed, aav1alpha1.AccountUnclaimed, aav1alpha1.AccountClaimFailed,
		aav1alpha1.CCSAccountClaimFailed, aav1alpha1.InvalidAccountClaim,
		aav1alpha1.AuthenticationFailed, aav1alpha1.ClientError, aav1alpha1.InternalError:
		return string(conditionType)
	default:
		return "Other"
	}
}

func safeConditionStatus(status corev1.ConditionStatus) string {
	switch status {
	case corev1.ConditionTrue, corev1.ConditionFalse, corev1.ConditionUnknown:
		return string(status)
	default:
		return "Other"
	}
}

// claimConditionPairs renders at most limit conditions as "Type=Status".
func claimConditionPairs(conditions []aav1alpha1.AccountClaimCondition, limit int) []string {
	if limit <= 0 {
		return nil
	}
	pairs := make([]string, 0, min(len(conditions), limit))
	for _, condition := range conditions {
		if len(pairs) >= limit {
			break
		}
		pairs = append(pairs, fmt.Sprintf("%s=%s",
			safeConditionType(condition.Type), safeConditionStatus(condition.Status)))
	}
	return pairs
}

// claimSnapshotFields builds the log key/value pairs for the failure snapshot. readErr is
// the result of the single diagnostic read; claim is only consulted when readErr is nil.
func claimSnapshotFields(claimKey client.ObjectKey, claim *aav1alpha1.AccountClaim, readErr error, poll claimPollStats) []any {
	outcome := poll.lastOutcome
	if outcome == "" {
		outcome = pollOutcomeNone
	}
	fields := []any{
		"claimNamespace", claimKey.Namespace,
		"claimName", claimKey.Name,
		"pollReadErrors", poll.readErrors,
		"pollEmptyStateReads", poll.emptyStateReads,
		"pollLastOutcome", outcome,
		"pollLastObservedState", safeClaimState(poll.lastState),
		"claimFound", readErr == nil,
	}
	if readErr == nil && claim != nil {
		fields = append(fields,
			"claimState", safeClaimState(claim.Status.State),
			"claimConditionCount", len(claim.Status.Conditions),
			"claimConditions", claimConditionPairs(claim.Status.Conditions, maxDiagnosticConditions),
		)
	}
	return fields
}

// logClaimFailureSnapshot makes one short, best-effort read of the suite's own claim and
// logs the result. It is called only after a failure and only before cleanup deletes the
// claim. A failed read is reported as claimFound=false; the error itself is never logged.
func logClaimFailureSnapshot(ctx context.Context, logger logr.Logger, k8sClient client.Client, claimKey client.ObjectKey, poll claimPollStats) {
	ctx, cancel := context.WithTimeout(ctx, diagnosticsTimeout)
	defer cancel()

	claim := &aav1alpha1.AccountClaim{}
	err := k8sClient.Get(ctx, claimKey, claim)
	logger.Info("AAO Hive failure diagnostics: fake AccountClaim snapshot",
		claimSnapshotFields(claimKey, claim, err, poll)...)
}
