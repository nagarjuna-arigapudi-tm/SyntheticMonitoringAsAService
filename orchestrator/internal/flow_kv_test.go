package internal_test

import "testing"

// TestFlowsOnKVStore runs the scheduling, hand-off, heartbeat/requeue,
// reporting, failover and tenant flows against the key-value store (the logic used
// with DynamoDB, Firestore and Cosmos DB) instead of the in-memory store.
func TestFlowsOnKVStore(t *testing.T) {
	useKV = true
	defer func() { useKV = false }()
	for name, f := range map[string]func(*testing.T){
		"handoff-heartbeat-requeue-report": TestEndToEndHandoffHeartbeatRequeueReport,
		"bad-signature":                    TestBadSignatureRejected,
		"scheduler-no-duplicates":          TestSchedulerRecoversWithoutDuplicates,
		"leader-failover-to-dr":            TestLeaderFailoverToDR,
		"tenant-roles-and-isolation":       TestTenantRolesAndIsolation,
		"tenant-jobs-wait-for-upgrade":     TestTenantJobsWaitForUpgrade,
		"legacy-secrets-default-org":       TestLegacySecretsStayInDefaultOrg,
	} {
		t.Run(name, f)
	}
}
