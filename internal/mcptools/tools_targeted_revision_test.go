package mcptools

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aoci-spec/aoci-code/internal/baseline"
	"github.com/aoci-spec/aoci-code/internal/codebatch"
	"github.com/aoci-spec/aoci-code/internal/cognition"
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
