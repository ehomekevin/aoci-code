package mcptools

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aoci-spec/aoci-code/internal/baseline"
	"github.com/aoci-spec/aoci-code/internal/codebatch"
	"github.com/aoci-spec/aoci-code/internal/cognition"
	afs "github.com/aoci-spec/aoci-code/internal/fs"
	"github.com/aoci-spec/aoci-code/internal/volumegovernance"
)

const (
	revisionFirst  = "code:optimized/0000.go"
	revisionSecond = "code:optimized/0001.go"
	revisionThird  = "code:optimized/0002.go"
)

func revisionMaintain(t *testing.T, session *mcp.ClientSession, refs ...string) string {
	t.Helper()
	return callVolumeTool(t, session, "aoci_maintain", map[string]any{"intent": "targeted_revision", "object_refs": refs})
}

func issuedRevision(t *testing.T, session *mcp.ClientSession, refs ...string) optimizationMaintainPayload {
	t.Helper()
	raw := revisionMaintain(t, session, refs...)
	var batch optimizationMaintainPayload
	if err := json.Unmarshal([]byte(raw), &batch); err != nil || batch.CodePlan == nil || len(batch.Candidates) != len(refs) {
		t.Fatalf("targeted revision was not issued: %s (%v)", raw, err)
	}
	return batch
}

func replaceRevisionDescription(_ int, item optimizationCandidatePayload) string {
	return strings.Replace(item.ExistingEntry, "represent optimization fixture", "describes the exported fixture value", 1)
}

func verifyRevisionGovernance(t *testing.T, root string) *volumegovernance.Facts {
	t.Helper()
	loaded, fail := loadCognitionCtx(root)
	if fail != nil {
		t.Fatal(fail)
	}
	facts, err := volumegovernance.Assess(root, loaded.cfg, loaded.set)
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestTargetedRevisionWritesOnlyNamedDescriptionsAndVolumeRecord(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 4)
	writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
	writeVolumeTestFile(t, root, "optimized/new.go", "package optimized\nconst Added = 1\n")
	before := verifyRevisionGovernance(t, root)
	if before.GovernanceAligned || len(before.CodeDrift.Stale) == 0 || len(before.CodeDrift.Missing) == 0 {
		t.Fatalf("fixture must have ordinary drift: %#v", before.CodeDrift)
	}
	paths := []string{"aoci.txt", "aoci.meta.txt", "aoci.code.txt", ".aoci/baseline.json"}
	assets := readTargetedRevisionFiles(t, root, paths...)
	session := connectMCPClient(t, root)
	batch := issuedRevision(t, session, revisionSecond, revisionFirst)
	if batch.Aligned || batch.Governance.GovernanceAligned || len(batch.Candidates) != 2 {
		t.Fatalf("revision obscured ordinary governance: %#v", batch)
	}
	afterIssue := readTargetedRevisionFiles(t, root, paths...)
	if !reflect.DeepEqual(assets, afterIssue) {
		t.Fatal("issuance changed formal bytes")
	}
	args := optimizationUpdateArguments(batch, replaceRevisionDescription)
	raw := callVolumeTool(t, session, "aoci_update_entry", args)
	var applied optimizationUpdatePayload
	if err := json.Unmarshal([]byte(raw), &applied); err != nil || applied.Status != autoStatusApplied ||
		applied.Aligned || applied.Applied != 2 || !applied.FormalWritesStarted {
		t.Fatalf("unexpected targeted Apply: %s (%v)", raw, err)
	}
	after := readTargetedRevisionFiles(t, root, paths...)
	wantCode := string(assets["aoci.code.txt"])
	for i, item := range batch.Candidates {
		wantCode = strings.Replace(wantCode, item.ExistingEntry, replaceRevisionDescription(i, item), 1)
	}
	if string(after["aoci.code.txt"]) != wantCode || !bytes.Equal(assets["aoci.txt"], after["aoci.txt"]) ||
		!bytes.Equal(assets["aoci.meta.txt"], after["aoci.meta.txt"]) {
		t.Fatal("Apply changed unrelated formal bytes")
	}
	var oldBaseline, newBaseline baseline.Baseline
	if err := json.Unmarshal(assets[".aoci/baseline.json"], &oldBaseline); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after[".aoci/baseline.json"], &newBaseline); err != nil {
		t.Fatal(err)
	}
	if got := newBaseline.Files["aoci.code.txt"].SHA256; got != codebatch.BytesSHA256(after["aoci.code.txt"]) ||
		got == oldBaseline.Files["aoci.code.txt"].SHA256 {
		t.Fatalf("Code Volume and Baseline mismatch: %s", got)
	}
	newBaseline.Files["aoci.code.txt"] = oldBaseline.Files["aoci.code.txt"]
	if !reflect.DeepEqual(oldBaseline, newBaseline) {
		t.Fatal("Apply rewrote a non-Volume Baseline record")
	}
	if current := verifyRevisionGovernance(t, root); !reflect.DeepEqual(current.Findings, before.Findings) ||
		!reflect.DeepEqual(current.CodeDrift, before.CodeDrift) {
		t.Fatalf("ordinary governance changed: before=%#v after=%#v", before.Findings, current.Findings)
	}
	// A lost response can retry the exact committed payload through normal
	// Entries replay without touching the Volume or re-advancing Baseline.
	raw = callVolumeTool(t, session, "aoci_update_entry", args)
	if !strings.Contains(raw, `"status":"applied"`) || !reflect.DeepEqual(after, readTargetedRevisionFiles(t, root, paths...)) {
		t.Fatalf("revision retry did not prove the existing postimage: %s", raw)
	}
}

func TestTargetedRevisionRejectsMissingAndDriftedTargetsTogether(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
	writeVolumeTestFile(t, root, "optimized/unindexed.go", "package optimized\nconst Added = 1\n")
	session := connectMCPClient(t, root)
	raw := revisionMaintain(t, session, revisionFirst, revisionThird, "code:optimized/unindexed.go")
	var response struct {
		Status   string
		Rejected []revisionRejection `json:"rejected_targets"`
	}
	want := []revisionRejection{
		{revisionThird, "stale_source"}, {"code:optimized/unindexed.go", "missing_entry"},
	}
	if err := json.Unmarshal([]byte(raw), &response); err != nil || response.Status != autoStatusStopped ||
		!reflect.DeepEqual(response.Rejected, want) {
		t.Fatalf("wrong rejection distribution: %s (%v)", raw, err)
	}
	// A good target in the rejected request did not get a receipt.
	if batch := issuedRevision(t, session, revisionFirst); len(batch.Candidates) != 1 {
		t.Fatal("partial issuance survived an ineligible request")
	}
}

func TestTargetedRevisionRejectsChangesOutsideFRASEntries(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	session := connectMCPClient(t, root)
	batch := issuedRevision(t, session, revisionFirst)
	paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
	before := readTargetedRevisionFiles(t, root, paths...)
	args := optimizationUpdateArguments(batch, func(_ int, c optimizationCandidatePayload) string {
		return strings.Replace(c.ExistingEntry, "[CD5S]", "[CD7S]", 1)
	})
	if raw := callVolumeTool(t, session, "aoci_update_entry", args); !strings.Contains(raw, "targeted_revision_outside_description_fields") {
		t.Fatalf("changed Tag received the wrong verdict: %s", raw)
	}
	args = optimizationUpdateArguments(batch, replaceRevisionDescription)
	args["removals"] = []map[string]string{{"path": "optimized/0002.go"}}
	if raw := callVolumeTool(t, session, "aoci_update_entry", args); !strings.Contains(raw, "targeted_revision_requires_exclusive_complete_batch") {
		t.Fatalf("mixed removal received the wrong verdict: %s", raw)
	}
	if !reflect.DeepEqual(before, readTargetedRevisionFiles(t, root, paths...)) {
		t.Fatal("rejected request changed formal bytes")
	}
}

func TestTargetedRevisionRejectsBaselineMismatchAndConcurrentBatches(t *testing.T) {
	t.Run("volume_mismatch", func(t *testing.T) {
		root := buildManagedScopeCognitionOptimizationRepo(t, 3)
		before := readTargetedRevisionFiles(t, root, "aoci.code.txt")
		writeVolumeTestFile(t, root, "aoci.code.txt", strings.Replace(
			string(before["aoci.code.txt"]), "represent optimization fixture 0002", "describe an unbound third-party change", 1))
		if raw := revisionMaintain(t, connectMCPClient(t, root), revisionFirst); !strings.Contains(raw, "targeted_revision_volume_baseline_mismatch") {
			t.Fatalf("unbound Volume received the wrong verdict: %s", raw)
		}
	})
	t.Run("competing_revision", func(t *testing.T) {
		root := buildManagedScopeCognitionOptimizationRepo(t, 3)
		first, second := connectMCPClient(t, root), connectMCPClient(t, root)
		issuedRevision(t, first, revisionFirst)
		if raw := revisionMaintain(t, second, revisionSecond); !strings.Contains(raw, "targeted_revision_concurrent_batch") {
			t.Fatalf("concurrent revision was not refused: %s", raw)
		}
	})
	t.Run("database_batch", func(t *testing.T) {
		root := databaseCognitionWriteFixture(t, []string{"users"})
		session := connectMCPClient(t, root)
		database := callVolumeTool(t, session, "aoci_maintain", map[string]any{"scope": cognition.ScopeDatabase})
		if !strings.Contains(database, `"batch_id"`) {
			t.Fatalf("fixture did not issue Database batch: %s", database)
		}
		if raw := revisionMaintain(t, session, "code:main.go"); !strings.Contains(raw, "targeted_revision_concurrent_batch") {
			t.Fatalf("active Database batch did not prevent revision: %s", raw)
		}
	})
	t.Run("ordinary_batch_issued_after_revision", func(t *testing.T) {
		root := buildManagedScopeCognitionOptimizationRepo(t, 3)
		writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
		first, second := connectMCPClient(t, root), connectMCPClient(t, root)
		batch := issuedRevision(t, first, revisionFirst)
		ordinary := maintainVolumeBatch(t, second)
		if ordinary.CodePlan == nil {
			t.Fatalf("fixture did not issue ordinary drift batch: %#v", ordinary)
		}
		if raw := revisionMaintain(t, first, revisionSecond); !strings.Contains(raw, "targeted_revision_concurrent_batch") {
			t.Fatalf("ordinary batch did not block new revision: %s", raw)
		}
		if raw := callVolumeTool(t, first, "aoci_update_entry", optimizationUpdateArguments(batch, replaceRevisionDescription)); !strings.Contains(raw, "targeted_revision_concurrent_batch") {
			t.Fatalf("ordinary batch did not block Apply: %s", raw)
		}
	})
}

func TestTargetedRevisionRecoveryPreservesExactBaselinePair(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
	session := connectMCPClient(t, root)
	batch := issuedRevision(t, session, revisionFirst)
	args := optimizationUpdateArguments(batch, replaceRevisionDescription)
	old := readTargetedRevisionFiles(t, root, "aoci.code.txt", ".aoci/baseline.json")

	original := writeAtomicIndex
	t.Cleanup(func() { writeAtomicIndex = original })
	writeAtomicIndex = func(path string, data []byte, expected string) error {
		if err := original(path, data, expected); err != nil {
			return err
		}
		return errors.New("interrupted after publishing Code Volume")
	}
	raw := callVolumeTool(t, session, "aoci_update_entry", args)
	writeAtomicIndex = original
	cut := readTargetedRevisionFiles(t, root, "aoci.code.txt", ".aoci/baseline.json")
	if !strings.Contains(raw, "recovery") || bytes.Equal(cut["aoci.code.txt"], old["aoci.code.txt"]) ||
		!bytes.Equal(cut[".aoci/baseline.json"], old[".aoci/baseline.json"]) {
		t.Fatalf("expected cut between Volume and Baseline: %s", raw)
	}
	if raw := revisionMaintain(t, session, revisionSecond); !strings.Contains(raw, "targeted_revision_recovery_or_formal_conflict") {
		t.Fatalf("fresh issuance ignored pending recovery: %s", raw)
	}

	// A third-party Baseline edit between the two publications must not be
	// absorbed in the proof for the Code Volume this transaction wrote.
	foreign := append(append([]byte{}, cut[".aoci/baseline.json"]...), '\n')
	if err := os.WriteFile(filepath.Join(root, ".aoci/baseline.json"), foreign, 0o644); err != nil {
		t.Fatal(err)
	}
	if raw := callVolumeTool(t, session, "aoci_update_entry", args); !strings.Contains(raw, "targeted_revision_baseline_recovery_conflict") {
		t.Fatalf("unproven Baseline received the wrong verdict: %s", raw)
	}
	if got := readTargetedRevisionFiles(t, root, ".aoci/baseline.json")[".aoci/baseline.json"]; !bytes.Equal(got, foreign) {
		t.Fatal("revision overwrote third-party Baseline bytes")
	}
	if err := os.WriteFile(filepath.Join(root, ".aoci/baseline.json"), cut[".aoci/baseline.json"], 0o644); err != nil {
		t.Fatal(err)
	}
	if raw := callVolumeTool(t, session, "aoci_update_entry", args); !strings.Contains(raw, `"status":"applied"`) {
		t.Fatalf("exact revision did not resume on the proven preimage: %s", raw)
	}
	state, _, err := baseline.Load(root)
	if err != nil || state.Files["aoci.code.txt"].SHA256 != codebatch.BytesSHA256(cut["aoci.code.txt"]) {
		t.Fatalf("recovered Baseline did not bind the published Code Volume: %v", err)
	}
}

func TestTargetedRevisionFindingsCompareUnrelatedTargetsAndMultiplicity(t *testing.T) {
	targets := map[string]bool{"optimized/0000.go": true}
	unrelated := volumegovernance.Finding{Code: "code_stale", Domain: "code", Target: "optimized/0002.go"}
	related := volumegovernance.Finding{Code: "code_stale", Domain: "code", Target: "optimized/0000.go"}
	if !revisionFindingsEqual([]volumegovernance.Finding{unrelated}, []volumegovernance.Finding{unrelated, related}, targets) ||
		revisionFindingsEqual([]volumegovernance.Finding{unrelated}, []volumegovernance.Finding{unrelated, unrelated}, targets) ||
		revisionFindingsEqual([]volumegovernance.Finding{unrelated}, []volumegovernance.Finding{}, targets) {
		t.Fatal("unrelated governance findings must be preserved as a multiset")
	}
}

func readTargetedRevisionFiles(t *testing.T, root string, paths ...string) map[string][]byte {
	t.Helper()
	result := make(map[string][]byte, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		result[path] = data
	}
	return result
}

func TestTargetedRevisionSerializesCompetingIssuance(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope string
		db    bool
	}{
		{name: "ordinary_code", scope: cognition.ScopeCode},
		{name: "ordinary_database", db: true},
		{name: "explicit_database", scope: cognition.ScopeDatabase, db: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var root, ref string
			if tc.db {
				root = databaseCognitionWriteFixture(t, []string{"users"})
				ref = "code:main.go"
			} else {
				root = buildManagedScopeCognitionOptimizationRepo(t, 3)
				ref = revisionFirst
				writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
			}
			first, second := connectMCPClient(t, root), connectMCPClient(t, root)
			batch := issuedRevision(t, first, ref)
			args := map[string]any{}
			if tc.scope != "" {
				args["scope"] = tc.scope
			}
			probe := make(chan string, 1)
			original := beforeVolumeBatchCommitLocked
			t.Cleanup(func() { beforeVolumeBatchCommitLocked = original })
			beforeVolumeBatchCommitLocked = func(lockedRoot string) {
				if lockedRoot == root {
					probe <- callVolumeToolQuiet(second, "aoci_maintain", args)
				}
			}
			raw := callVolumeTool(t, first, "aoci_update_entry", optimizationUpdateArguments(batch, appendRevisionDetail))
			select {
			case during := <-probe:
				if strings.Contains(during, `"batch_id":`) || !strings.Contains(during, "[write_conflict]") {
					t.Fatalf("competing Maintain was not excluded at the locked commit: %s", during)
				}
			default:
				t.Fatal("targeted Apply did not reach the locked commit")
			}
			if !strings.Contains(raw, `"status":"applied"`) {
				t.Fatalf("targeted Apply failed: %s", raw)
			}
			if after := callVolumeTool(t, second, "aoci_maintain", args); !strings.Contains(after, `"batch_id":`) {
				t.Fatalf("competing work was not issuable after the lock released: %s", after)
			}
		})
	}
}

func appendRevisionDetail(_ int, item optimizationCandidatePayload) string {
	return strings.Replace(item.ExistingEntry, " | R:", " (reviewed) | R:", 1)
}

func TestTargetedRevisionRejectsImpossibleActiveRecoveryPair(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
	pre := readTargetedRevisionFiles(t, root, paths...)
	session := connectMCPClient(t, root)
	args := optimizationUpdateArguments(issuedRevision(t, session, revisionFirst), replaceRevisionDescription)

	original := saveVolumeGovernanceReceipt
	t.Cleanup(func() { saveVolumeGovernanceReceipt = original })
	saveVolumeGovernanceReceipt = func(string, *atomicBatchPlan, *atomicBatchRecovery) (string, error) {
		return "", errors.New("interrupted after Baseline publication")
	}
	raw := callVolumeTool(t, session, "aoci_update_entry", args)
	saveVolumeGovernanceReceipt = original
	post := readTargetedRevisionFiles(t, root, paths...)
	if !strings.Contains(raw, `"status":"stopped"`) || bytes.Equal(pre[paths[0]], post[paths[0]]) ||
		bytes.Equal(pre[paths[1]], post[paths[1]]) {
		t.Fatalf("fixture did not retain the active receipt at the terminal pair: %s", raw)
	}
	writeVolumeTestFile(t, root, paths[0], string(pre[paths[0]]))
	assertRevisionStoppedWithoutWrites(t, root, session, args, "targeted_revision_recovery_order_conflict")

	// The same active receipt can still finish from a valid durable pair.
	writeVolumeTestFile(t, root, paths[0], string(post[paths[0]]))
	raw = callVolumeTool(t, session, "aoci_update_entry", args)
	if !strings.Contains(raw, `"status":"applied"`) || !reflect.DeepEqual(post, readTargetedRevisionFiles(t, root, paths...)) {
		t.Fatalf("active recovery could not complete from its terminal pair: %s", raw)
	}
}

func TestTargetedRevisionArchivedRecoveryOnlyProvesPostimage(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "competing_batch"
		if pending {
			name = "pending_recovery"
		}
		t.Run(name, func(t *testing.T) {
			root := buildManagedScopeCognitionOptimizationRepo(t, 3)
			paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
			pre := readTargetedRevisionFiles(t, root, paths...)
			first, second := connectMCPClient(t, root), connectMCPClient(t, root)
			args := optimizationUpdateArguments(issuedRevision(t, first, revisionFirst), replaceRevisionDescription)
			if raw := callVolumeTool(t, first, "aoci_update_entry", args); !strings.Contains(raw, `"status":"applied"`) {
				t.Fatalf("fixture did not complete the revision: %s", raw)
			}
			for _, path := range paths {
				writeVolumeTestFile(t, root, path, string(pre[path]))
			}
			writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
			ordinary := maintainVolumeBatch(t, second)
			if ordinary.CodePlan == nil {
				t.Fatalf("fixture did not issue the competing batch: %#v", ordinary)
			}
			if pending {
				original := writeAtomicIndex
				t.Cleanup(func() { writeAtomicIndex = original })
				writeAtomicIndex = func(path string, data []byte, expected string) error {
					if err := original(path, data, expected); err != nil {
						return err
					}
					return errors.New("interrupted ordinary Code publication")
				}
				cut := applyVolumeBatch(t, second, codeBatchArguments(wireCodePlan(ordinary)))
				writeAtomicIndex = original
				if cut.Status != autoStatusStopped || !cut.FormalWritesStarted {
					t.Fatalf("fixture did not leave a pending ordinary transaction: %#v", cut)
				}
				writeVolumeTestFile(t, root, paths[0], string(pre[paths[0]]))
				if !verifyRevisionGovernance(t, root).RecoveryPending {
					t.Fatal("ordinary transaction is not pending")
				}
			}
			assertRevisionStoppedWithoutWrites(t, root, first, args, "targeted_revision_archived_postimage_required")
		})
	}
}

func TestTargetedRevisionNoOpReplaysExactRequest(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
	before := readTargetedRevisionFiles(t, root, paths...)
	first := connectMCPClient(t, root)
	batch := issuedRevision(t, first, revisionFirst)
	args := optimizationUpdateArguments(batch, func(_ int, item optimizationCandidatePayload) string { return item.ExistingEntry })
	second := connectMCPClient(t, root)
	for _, session := range []*mcp.ClientSession{first, second} {
		raw := callVolumeTool(t, session, "aoci_update_entry", args)
		var outcome optimizationUpdatePayload
		if err := json.Unmarshal([]byte(raw), &outcome); err != nil || outcome.Status != autoStatusApplied ||
			outcome.Applied != 0 || outcome.FormalWritesStarted || !reflect.DeepEqual(before, readTargetedRevisionFiles(t, root, paths...)) {
			t.Fatalf("no-op request did not complete without formal writes: %s", raw)
		}
	}
	if current := issuedRevision(t, second, revisionFirst); current.CodePlan.BatchID == batch.CodePlan.BatchID {
		t.Fatal("a new revision reused a completed draft identity")
	}
	changedArgs := optimizationUpdateArguments(batch, replaceRevisionDescription)
	assertRevisionStoppedWithoutWrites(t, root, second, changedArgs, "targeted_revision_completed_no_op_replay_mismatch")
}

func TestTargetedRevisionReissuesArchivedBatchAfterRevert(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	first := completeRevisionRoundTrip(t, root)
	session := connectMCPClient(t, root)
	next := issuedRevision(t, session, revisionFirst)
	applyRevisionChange(t, session, next, replaceRevisionDescription)
	if next.CodePlan.BatchID == first.CodePlan.BatchID || next.Candidates[0].CandidateID == first.Candidates[0].CandidateID {
		t.Fatal("a new revision reused an archived batch or candidate identity")
	}
}

func TestTargetedRevisionIgnoresArchivedBatchesWhenIssuingAnotherTarget(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	completeRevisionRoundTrip(t, root)
	session := connectMCPClient(t, root)
	next := issuedRevision(t, session, revisionSecond)
	applyRevisionChange(t, session, next, replaceRevisionDescription)
}

func TestTargetedRevisionArchivedBatchCannotSubmitDifferentDescription(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	first := completeRevisionRoundTrip(t, root)
	session := connectMCPClient(t, root)
	changedArgs := optimizationUpdateArguments(first, appendRevisionDetail)
	assertRevisionStoppedWithoutWrites(t, root, session, changedArgs, "targeted_revision_archived_postimage_required")
}

func TestTargetedRevisionDiscoversBlockingDraft(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	first := issuedRevision(t, connectMCPClient(t, root), revisionFirst, revisionSecond)
	other := connectMCPClient(t, root)
	raw := callVolumeTool(t, other, "aoci_maintain", map[string]any{"intent": "targeted_revision"})
	var listing struct {
		Drafts []revisionDraft `json:"targeted_revision_drafts"`
	}
	want := []revisionDraft{{BatchID: first.CodePlan.BatchID, ObjectRefs: []string{revisionFirst, revisionSecond}}}
	if err := json.Unmarshal([]byte(raw), &listing); err != nil || !reflect.DeepEqual(listing.Drafts, want) {
		t.Fatalf("expected the blocking draft, got %s", raw)
	}
	raw = revisionMaintain(t, other, revisionThird)
	if !strings.Contains(raw, "targeted_revision_concurrent_batch") || !strings.Contains(raw, first.CodePlan.BatchID) ||
		!strings.Contains(raw, revisionFirst) || !strings.Contains(raw, revisionSecond) {
		t.Fatalf("missing blocking batch and targets: %s", raw)
	}
}

func TestTargetedRevisionSupersedesOnlyTheNamedDraft(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	first := issuedRevision(t, connectMCPClient(t, root), revisionFirst, revisionSecond)
	session := connectMCPClient(t, root)
	request := map[string]any{"intent": "targeted_revision", "object_refs": []string{revisionFirst},
		"batch_id": strings.Repeat("0", 64)}
	if raw := callVolumeTool(t, session, "aoci_maintain", request); !strings.Contains(raw, "supersede_requires_current_other_draft") {
		t.Fatalf("unknown batch ID superseded a draft: %s", raw)
	}
	request["batch_id"] = first.CodePlan.BatchID
	raw := callVolumeTool(t, session, "aoci_maintain", request)
	var next optimizationMaintainPayload
	if err := json.Unmarshal([]byte(raw), &next); err != nil || next.CodePlan == nil || next.CodePlan.BatchID == first.CodePlan.BatchID {
		t.Fatalf("could not replace the named draft: %s", raw)
	}
	assertRevisionStoppedWithoutWrites(t, root, session, optimizationUpdateArguments(first, replaceRevisionDescription), "code_revision_draft_superseded")
	args := optimizationUpdateArguments(next, func(_ int, item optimizationCandidatePayload) string { return item.ExistingEntry })
	if raw := callVolumeTool(t, session, "aoci_update_entry", args); !strings.Contains(raw, `"status":"applied"`) {
		t.Fatalf("could not finish the replacement draft: %s", raw)
	}
	if fresh := issuedRevision(t, session, revisionFirst, revisionSecond); fresh.CodePlan.BatchID == first.CodePlan.BatchID {
		t.Fatal("reissuing the original targets revived the superseded identity")
	}
}

func TestOrdinaryMaintainReclaimsExitedWriterLock(t *testing.T) {
	const writerRoot = "AOCI_TEST_EXITED_WRITER_ROOT"
	if root := os.Getenv(writerRoot); root != "" {
		if _, err := afs.AcquireIndexLock(root); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	writeVolumeTestFile(t, root, "optimized/0002.go", "package optimized\nconst Value2 = -1\n")
	writer := exec.Command(os.Args[0], "-test.run=^TestOrdinaryMaintainReclaimsExitedWriterLock$")
	writer.Env = append(os.Environ(), writerRoot+"="+root)
	if output, err := writer.CombinedOutput(); err != nil {
		t.Fatalf("writer failed to lock: %v: %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(root, ".aoci", "lock")); err != nil {
		t.Fatalf("writer did not leave the lock behind: %v", err)
	}
	start := time.Now()
	raw := callVolumeTool(t, connectMCPClient(t, root), "aoci_maintain", map[string]any{})
	var batch optimizationMaintainPayload
	if err := json.Unmarshal([]byte(raw), &batch); err != nil || batch.CodePlan == nil || time.Since(start) >= afs.DefaultLockTimeout {
		t.Fatalf("ordinary Maintain did not issue promptly after the writer exited: %s", raw)
	}
}

func TestTargetedRevisionArchiveTwinCannotReopenPreimage(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	session := connectMCPClient(t, root)
	first := issuedRevision(t, session, revisionFirst)
	args := optimizationUpdateArguments(first, replaceRevisionDescription)
	applyRevisionChange(t, session, first, replaceRevisionDescription)
	history, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(entriesRecoveryHistory), "entries-*.json"))
	if err != nil || len(history) != 1 {
		t.Fatalf("expected one completed archive: %v (%v)", history, err)
	}
	data, err := os.ReadFile(history[0])
	if err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(".aoci", "transactions", filepath.Base(history[0]))
	writeVolumeTestFile(t, root, active, string(data))
	paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
	after := readTargetedRevisionFiles(t, root, paths...)
	raw := callVolumeTool(t, session, "aoci_update_entry", args)
	if !strings.Contains(raw, `"status":"applied"`) || !reflect.DeepEqual(after, readTargetedRevisionFiles(t, root, paths...)) {
		t.Fatalf("could not close an archive interruption at the terminal pair: %s", raw)
	}
	revert := issuedRevision(t, session, revisionFirst)
	applyRevisionChange(t, session, revert, func(_ int, _ optimizationCandidatePayload) string {
		return first.Candidates[0].ExistingEntry
	})
	writeVolumeTestFile(t, root, active, string(data))
	assertRevisionStoppedWithoutWrites(t, root, session, args, "targeted_revision_archived_postimage_required")
}

func TestTargetedRevisionNamesInvalidArchive(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	key := strings.Repeat("a", 64)
	path := filepath.Join(entriesRecoveryHistory, "entries-"+key+".json")
	writeVolumeTestFile(t, root, path, "{}\n")
	raw := revisionMaintain(t, connectMCPClient(t, root), revisionFirst)
	if !strings.Contains(raw, "targeted_revision_batch_state_unavailable") ||
		!strings.Contains(raw, filepath.Base(path)) {
		t.Fatalf("invalid archive was not named: %s", raw)
	}
}

func TestTargetedRevisionNamesInvalidCompletionProof(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	session := connectMCPClient(t, root)
	first := issuedRevision(t, session, revisionFirst)
	applyRevisionChange(t, session, first, replaceRevisionDescription)
	files, err := filepath.Glob(filepath.Join(governanceReceiptDirectory(root), "entries-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one completion proof: %v (%v)", files, err)
	}
	archives, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(entriesRecoveryHistory), "entries-*.json"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("expected one archive: %v (%v)", archives, err)
	}
	if err := os.WriteFile(files[0], []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
	before := readTargetedRevisionFiles(t, root, paths...)
	raw := revisionMaintain(t, session, revisionSecond)
	if !strings.Contains(raw, "targeted_revision_batch_state_unavailable") ||
		!strings.Contains(raw, ".aoci/governance/"+filepath.Base(files[0])) ||
		strings.Contains(raw, filepath.Base(archives[0])) {
		t.Fatalf("refusal must name the damaged proof: %s", raw)
	}
	if !reflect.DeepEqual(before, readTargetedRevisionFiles(t, root, paths...)) {
		t.Fatal("refusal changed the Volume or Baseline")
	}
}

func TestTargetedRevisionRequiresCompletionProofForArchivedID(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	session := connectMCPClient(t, root)
	first := issuedRevision(t, session, revisionFirst)
	applyRevisionChange(t, session, first, replaceRevisionDescription)
	current := issuedRevision(t, session, revisionSecond)
	files, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(entriesRecoveryHistory), "entries-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one archive: %v (%v)", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(files[0]), "entries-"), ".json")
	archive, err := decodeAtomicBatchRecovery(data, key)
	if err != nil {
		t.Fatal(err)
	}
	archive.CodeBatchID = current.CodePlan.BatchID
	for _, batchKey := range []string{key, strings.Repeat("b", 64)} {
		archive.BatchKey = batchKey
		modified, err := json.Marshal(archive)
		if err != nil {
			t.Fatal(err)
		}
		path := archivedAtomicBatchRecoveryPath(root, batchKey)
		if err := os.WriteFile(path, modified, 0o644); err != nil {
			t.Fatal(err)
		}
		raw := revisionMaintain(t, session, revisionThird)
		if !strings.Contains(raw, "entries_archive_completion_unproven") || !strings.Contains(raw, filepath.Base(path)) {
			t.Fatalf("archive supplied an unproven completed identity: %s", raw)
		}
		if batchKey == key {
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if raw := revisionMaintain(t, session, revisionThird); !strings.Contains(raw, current.CodePlan.BatchID) {
		t.Fatalf("current draft was hidden after repairing the archive: %s", raw)
	}
}

func TestTargetedRevisionRecoveryGuidesSourceRestore(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	path := filepath.Join(root, "optimized", "0000.go")
	originalSource, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	session := connectMCPClient(t, root)
	args := optimizationUpdateArguments(issuedRevision(t, session, revisionFirst), replaceRevisionDescription)
	priorWrite := writeAtomicIndex
	t.Cleanup(func() { writeAtomicIndex = priorWrite })
	writeAtomicIndex = func(pathToWrite string, data []byte, oldSHA string) error {
		if err := priorWrite(pathToWrite, data, oldSHA); err != nil {
			return err
		}
		return os.WriteFile(path, []byte("package optimized\nconst Value0 = -1\n"), 0o644)
	}
	first := callVolumeTool(t, session, "aoci_update_entry", args)
	writeAtomicIndex = priorWrite
	retry := callVolumeTool(t, session, "aoci_update_entry", args)
	for _, raw := range []string{first, retry} {
		if !strings.Contains(raw, `"status":"stopped"`) ||
			!strings.Contains(raw, `"next_action":"`+revisionSourceRecoveryAction+`"`) ||
			!strings.Contains(raw, `"safe_repair_action":"`+revisionSourceRecoveryAction+`"`) {
			t.Fatalf("source recovery guidance must agree on restore and exact replay: %s", raw)
		}
	}
	if err := os.WriteFile(path, originalSource, 0o644); err != nil {
		t.Fatal(err)
	}
	if raw := callVolumeTool(t, session, "aoci_update_entry", args); !strings.Contains(raw, `"status":"applied"`) {
		t.Fatalf("could not complete the bound recovery after restoring source: %s", raw)
	}
}

func TestTargetedRevisionLockContractNamesOrdinaryPublication(t *testing.T) {
	data, err := os.ReadFile("../../spec/public/aoci-cognition-volumes-v1.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(strings.Fields(string(data)), " "),
		"Ordinary Code and Database authoring receipt publication shares the repository index lock with targeted Apply.") {
		t.Fatal("the specification must limit shared receipt publication locking to ordinary Code and Database batches")
	}
}

func completeRevisionRoundTrip(t *testing.T, root string) optimizationMaintainPayload {
	t.Helper()
	const volume = "aoci.code.txt"
	before := readTargetedRevisionFiles(t, root, volume)
	session := connectMCPClient(t, root)
	first := issuedRevision(t, session, revisionFirst)
	applyRevisionChange(t, session, first, replaceRevisionDescription)
	restore := issuedRevision(t, session, revisionFirst)
	applyRevisionChange(t, session, restore, func(_ int, _ optimizationCandidatePayload) string {
		return first.Candidates[0].ExistingEntry
	})
	if !reflect.DeepEqual(before, readTargetedRevisionFiles(t, root, volume)) {
		t.Fatal("ordinary revision back to the original description did not restore the exact Code Volume")
	}
	return first
}

func applyRevisionChange(t *testing.T, session *mcp.ClientSession, batch optimizationMaintainPayload,
	author func(int, optimizationCandidatePayload) string) {
	t.Helper()
	raw := callVolumeTool(t, session, "aoci_update_entry", optimizationUpdateArguments(batch, author))
	var outcome optimizationUpdatePayload
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil || outcome.Status != autoStatusApplied ||
		outcome.Applied != 1 || !outcome.FormalWritesStarted {
		t.Fatalf("expected one applied description change, got %s", raw)
	}
}

func TestTargetedRevisionApplyChecksUnrelatedGovernance(t *testing.T) {
	root := buildManagedScopeCognitionOptimizationRepo(t, 3)
	session := connectMCPClient(t, root)
	batch := issuedRevision(t, session, revisionFirst)

	original := beforeRevisionProjectedGovernance
	t.Cleanup(func() { beforeRevisionProjectedGovernance = original })
	var once sync.Once
	probe := make(chan error, 1)
	beforeRevisionProjectedGovernance = func(repo string) {
		if repo == root {
			once.Do(func() {
				probe <- os.WriteFile(filepath.Join(repo, "optimized/0002.go"),
					[]byte("package optimized\nconst Value2 = -999\n"), 0o644)
			})
		}
	}
	assertRevisionStoppedWithoutWrites(t, root, session, optimizationUpdateArguments(batch, replaceRevisionDescription),
		"targeted_revision_unrelated_governance_changed")
	if err := <-probe; err != nil {
		t.Fatal(err)
	}
	facts := verifyRevisionGovernance(t, root)
	if !reflect.DeepEqual(facts.CodeDrift.Stale, []string{"optimized/0002.go"}) {
		t.Fatalf("fixture did not introduce exactly one unrelated finding: %#v", facts.CodeDrift)
	}
}

func assertRevisionStoppedWithoutWrites(t *testing.T, root string, session *mcp.ClientSession, args map[string]any, reason string) {
	t.Helper()
	paths := []string{"aoci.code.txt", ".aoci/baseline.json"}
	before := readTargetedRevisionFiles(t, root, paths...)
	raw := callVolumeTool(t, session, "aoci_update_entry", args)
	var outcome optimizationUpdatePayload
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil || outcome.Status != autoStatusStopped ||
		outcome.Applied != 0 || outcome.FormalWritesStarted || !strings.Contains(raw, reason) {
		t.Fatalf("expected %s without formal writes, got %s", reason, raw)
	}
	if !reflect.DeepEqual(before, readTargetedRevisionFiles(t, root, paths...)) {
		t.Fatal("rejected revision changed the Code Volume or Baseline")
	}
}
