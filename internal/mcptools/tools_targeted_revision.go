package mcptools

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aoci-spec/aoci-code/internal/baseline"
	"github.com/aoci-spec/aoci-code/internal/codebatch"
	"github.com/aoci-spec/aoci-code/internal/cognition"
	"github.com/aoci-spec/aoci-code/internal/cognitionoptimization"
	"github.com/aoci-spec/aoci-code/internal/cognitiontxn"
	"github.com/aoci-spec/aoci-code/internal/dbcognition"
	afs "github.com/aoci-spec/aoci-code/internal/fs"
	"github.com/aoci-spec/aoci-code/internal/index"
	"github.com/aoci-spec/aoci-code/internal/ledger"
	"github.com/aoci-spec/aoci-code/internal/machinecontract"
	"github.com/aoci-spec/aoci-code/internal/managedstate"
	"github.com/aoci-spec/aoci-code/internal/volumegovernance"
)

type revisionRejection struct {
	ObjectRef string `json:"object_ref"`
	Reason    string `json:"reason"`
}

const (
	revisionSourceMoved          = "targeted_revision_source_moved"
	revisionSourceRecoveryAction = "restore_target_source_to_issued_sha256_then_retry_same_targeted_revision"
)

type revisionDraft struct {
	BatchID    string   `json:"batch_id"`
	ObjectRefs []string `json:"object_refs"`
}

func describeRevisionDraft(receipt codebatch.Receipt) revisionDraft {
	draft := revisionDraft{BatchID: receipt.BatchID}
	for _, target := range receipt.Targets {
		draft.ObjectRefs = append(draft.ObjectRefs, target.ObjectRef)
	}
	return draft
}

func revisionConflict(reason string) *Fail {
	return &Fail{Code: errWriteConflict, Msg: "targeted_revision_" + reason}
}

func revisionBatchStateUnavailable(err error) *Fail {
	fail := revisionConflict("batch_state_unavailable")
	fail.Hint = localeSafeWriteDetail(err.Error())
	return fail
}

func handleTargetedRevisionMaintain(root, serviceVersion string, input maintainIn, session *cognitionRefreshSession) *mcp.CallToolResult {
	start := time.Now()
	if (len(input.ObjectRefs) == 0 && input.BatchID != "") || (input.Scope != "" && input.Scope != cognition.ScopeCode) {
		return failResult(&Fail{Code: errBadArgs, Msg: "targeted_revision_requires_explicit_code_object_refs"})
	}
	lock, fail := acquireBatchCommitLock(root)
	if fail != nil {
		return failResult(fail)
	}
	defer releaseBatchCommitLock(lock)
	loaded, fail := loadCognitionCtx(root)
	if fail != nil {
		return failResult(fail)
	}
	if loaded.set.LayoutMode != cognition.LayoutVolumesV1 {
		return failResult(&Fail{Code: errBadArgs, Msg: "targeted_revision_requires_volumes_v1"})
	}
	facts, snapshot, err := volumegovernance.AssessWithSnapshot(root, loaded.cfg, loaded.set)
	if err != nil {
		return failResult(revisionConflict("governance_unavailable"))
	}
	if fail := validateRevisionRepository(loaded, facts); fail != nil {
		return failResult(fail)
	}
	ids := parallelIdentitiesOf(facts, loaded.set)
	archived, err := archivedRevisionIDs(root)
	if err != nil {
		return failResult(revisionBatchStateUnavailable(err))
	}
	if len(input.ObjectRefs) == 0 {
		current, err := codebatch.CurrentSingleReceipts(root, ids, "", archived)
		if err != nil {
			return failResult(revisionBatchStateUnavailable(err))
		}
		drafts := []revisionDraft{}
		for _, receipt := range current {
			if receipt.IsRevision() {
				drafts = append(drafts, describeRevisionDraft(receipt))
			}
		}
		data, _ := json.Marshal(struct {
			Status string          `json:"status"`
			Drafts []revisionDraft `json:"targeted_revision_drafts"`
		}{autoStatusApplied, drafts})
		return textResult(string(data))
	}
	candidates, rejected := collectRevisionTargets(root, loaded, snapshot, input.ObjectRefs)
	if len(rejected) != 0 {
		data, _ := json.Marshal(struct {
			Status   string              `json:"status"`
			Reason   string              `json:"reason"`
			Rejected []revisionRejection `json:"rejected_targets"`
		}{autoStatusStopped, "targeted_revision_targets_ineligible", rejected})
		result := textResult(string(data))
		result.IsError = true
		return result
	}
	limit, transport := codeBatchLimit(loaded.cfg), maintainTransportBudget(loaded.cfg)
	if len(candidates) > limit {
		return failResult(&Fail{Code: errBadArgs, Msg: "targeted_revision_exceeds_batch_limit"})
	}
	ordered, _ := codebatch.Select(candidates, 0)
	plan, publish, err := codebatch.PrepareRevisionBatch(root, ids, ordered, limit, transport, archived)
	if err != nil {
		return failResult(revisionConflict("invalid_plan"))
	}
	var replaced codebatch.Receipt
	if input.BatchID != "" {
		replaced, err = codebatch.LoadReceipt(root, input.BatchID)
		_, completed := archived[input.BatchID]
		if err != nil || replaced.BatchID != input.BatchID || !replaced.IsRevision() || completed ||
			replaced.CompletedNoOp != nil || !codebatch.ReceiptCurrent(root, replaced, ids.CompositeIdentity,
			ids.ScopePolicyIdentity, ids.CodeVolumePath, ids.CodeVolumeSHA256) || input.BatchID == plan.BatchID {
			return failResult(revisionConflict("supersede_requires_current_other_draft"))
		}
	}
	if fail := refuseConcurrentRevisionBatch(root, loaded, facts, plan.BatchID, input.BatchID, archived); fail != nil {
		return failResult(fail)
	}
	const action = "author_complete_targeted_revision_batch"
	result := volumeMaintainResult{
		Version: 1, Status: autoStatusRepairRequired, Result: volumegovernance.ResultAuthoringRequired,
		Aligned: facts.GovernanceAligned, NextAction: action, RequestedScope: cognition.ScopeCode,
		AffectedDomains: []string{cognition.ScopeCode}, CodePlan: transportCodePlan(plan),
		Governance:     &volumegovernance.TransportFacts{Facts: facts},
		Receipt:        newVolumeCognitionReceipt(root, serviceVersion, loaded.set, mustVolumeScope(loaded.set)),
		OrphanRemovals: []string{}, Sets: volumeMaintainSets{Guard: []string{"root", "meta", cognition.ScopeCode}},
		Batch: volumeAuthoringBatch{LogicalPlan: plan.PlanID, BatchIdentity: plan.BatchID,
			TotalTargets: len(ordered), Included: len(ordered), MaxEntries: limit, TransportBudgetBytes: transport,
			CompleteCandidateSet: true, CompositeIdentity: facts.CompositeIdentity,
			ScopePolicyIdentity: facts.ManagedScope.PolicyIdentity, NextAction: action},
	}
	for _, c := range plan.Candidates {
		item := volumeMaintainCandidate{Domain: cognition.ScopeCode, Change: c.Change, ObjectRef: c.ObjectRef,
			Path: c.Path, ExistingEntry: c.ExistingEntry, ExistingEntrySHA256: codebatch.BytesSHA256([]byte(c.ExistingEntry)),
			SourceSHA256: c.SourceSHA256, CandidateID: c.CandidateID, ModelAuthoringOnly: true}
		result.Candidates = append(result.Candidates, item)
	}
	result.Sets.Write = candidateRefs(result.Candidates)
	result.Sets.Review = reviewClosure(loaded.set, result.Candidates)
	contract, err := buildAuthoringContract(loaded.cfg, loaded.set.Meta.Raw, []string{cognition.ScopeCode})
	if err != nil {
		return failResult(revisionConflict("authoring_contract_unavailable"))
	}
	attachAuthoringContract(&result, contract, []string{mcpMessage("volumes.targeted_revision.review")}, session, true)
	result.Metrics = autoMetrics{AOCIToolCalls: 1, DeterministicMs: elapsedMilliseconds(start), SemanticFiles: len(ordered)}
	data, fits, err := maintainPayload(result, loaded.cfg)
	if err != nil || !fits || len(data)+1 > transport {
		return failResult(&Fail{Code: errBadArgs, Msg: "targeted_revision_exceeds_transport_budget"})
	}
	// Retire first: interruption can leave no draft, but never two live drafts.
	if input.BatchID != "" {
		if err := codebatch.SupersedeRevisionDraft(root, replaced); err != nil {
			return failResult(revisionConflict("supersede_failed"))
		}
	}
	if err := publish(root); err != nil {
		return failResult(revisionConflict("receipt_issue_failed"))
	}
	ledger.Append(root, loaded.cfg.LedgerEnabled, ledger.Event{Op: "maintain", Source: ledger.SourceAgent,
		Result: ledger.ResultOK, PathsCount: len(ordered), AOCIToolCalls: 1, BatchID: plan.BatchID,
		GovernanceResult: facts.Result, NextAction: action, FormalWritesStarted: ledgerFlag(false)})
	return maintainResponse(data, result, session)
}

func validateRevisionRepository(loaded *cognitionRepoCtx, facts *volumegovernance.Facts) *Fail {
	if facts.RecoveryPending || facts.ThirdPartyConflict {
		return revisionConflict("recovery_or_formal_conflict")
	}
	if loaded.bl == nil || !facts.Code.Enabled || !facts.StructureValid || !facts.ManagedScope.Aligned ||
		facts.CodeDriftStatus != machinecontract.CodeDriftStatusEvaluated {
		return revisionConflict("governance_blocked")
	}
	for _, asset := range mustVolumeScope(loaded.set).Assets {
		if asset.State != cognition.AssetPresent {
			continue
		}
		record, bound := loaded.bl.Files[asset.Descriptor.Path]
		if (bound || asset.Descriptor.ID == cognition.ScopeCode) && record.SHA256 != asset.SHA256 {
			return revisionConflict("volume_baseline_mismatch")
		}
	}
	if facts.Result == volumegovernance.ResultBlocked && facts.NextRequiredAction != machinecontract.ActionReviewObservedEvidence {
		return revisionConflict("governance_blocked")
	}
	if len(facts.Budget.Violations) != 0 {
		return revisionConflict("budget_requires_repair")
	}
	return nil
}

func collectRevisionTargets(root string, loaded *cognitionRepoCtx, snapshot *managedstate.State, refs []string) ([]codebatch.Candidate, []revisionRejection) {
	asset := loaded.set.Volumes[cognition.ScopeCode]
	objects := make(map[string]*cognition.Object, len(asset.Objects))
	for i := range asset.Objects {
		object := &asset.Objects[i]
		objects[object.CanonicalRef] = object
	}
	var candidates []codebatch.Candidate
	var rejected []revisionRejection
	seen := map[string]bool{}
	for _, ref := range refs {
		rel := strings.TrimPrefix(ref, "code:")
		normalized, err := afs.NormalizeRelPath(rel)
		reason := ""
		switch {
		case ref != "code:"+normalized || err != nil || seen[ref]:
			reason = "invalid_or_duplicate_object_ref"
		case objects[ref] == nil:
			reason = "missing_entry"
		default:
			reason = revisionSourceReason(root, loaded.bl, snapshot, rel, "")
		}
		seen[ref] = true
		if reason != "" {
			rejected = append(rejected, revisionRejection{ref, reason})
			continue
		}
		candidates = append(candidates, codebatch.Candidate{Target: codebatch.Target{
			ObjectRef: ref, Path: rel, Change: codebatch.ChangeRevise,
			ExistingEntry: objects[ref].CanonicalLine, SourceSHA256: loaded.bl.Files[rel].SHA256,
		}})
	}
	return candidates, rejected
}

func revisionSourceReason(root string, state *baseline.Baseline, snapshot *managedstate.State, rel, issuedSHA string) string {
	if _, formal := cognition.FormalAssetOwner(rel); formal || state == nil {
		return "unbaselined_source"
	}
	record, ok := state.Files[rel]
	if !ok || baseline.EffectiveRole(record) != machinecontract.ScopeRoleIndex {
		return "unbaselined_source"
	}
	if snapshot != nil {
		live, tracked := snapshot.Snapshot[rel]
		if !tracked || baseline.EffectiveRole(live) != machinecontract.ScopeRoleIndex {
			return "source_outside_index_scope"
		}
	}
	digest, err := afs.HashRegularFileInRoot(root, rel)
	if err != nil {
		return "source_unavailable"
	}
	if digest != record.SHA256 || (issuedSHA != "" && digest != issuedSHA) {
		return "stale_source"
	}
	return ""
}

func refuseConcurrentRevisionBatch(root string, loaded *cognitionRepoCtx, facts *volumegovernance.Facts, batchID, replacing string, archived map[string]struct{}) *Fail {
	ids := parallelIdentitiesOf(facts, loaded.set)
	plan, err := codebatch.LoadParallelPlan(root)
	if err != nil || (plan == nil && strings.HasPrefix(codebatch.ParallelPlanMarker(root), "parallel-")) {
		return revisionConflict("batch_state_unavailable")
	}
	if plan != nil && plan.PlanHolds(ids) {
		proven, err := codebatch.ReplayProves(root, root, plan, ids.CodeVolumeSHA256)
		if err != nil {
			return revisionConflict("batch_state_unavailable")
		}
		if proven {
			siblings, _ := parallelSiblingStates(root, plan)
			if outstandingSiblingCount(siblings) > 0 {
				return revisionConflict("concurrent_batch")
			}
		}
	}
	databaseBatch, err := dbcognition.HasCurrentBatch(root, loaded.cfg.DatabaseSources, facts.DatabaseCognition)
	if err != nil {
		return revisionConflict("batch_state_unavailable")
	}
	if databaseBatch {
		return revisionConflict("concurrent_batch")
	}
	receipts, err := codebatch.CurrentSingleReceipts(root, ids, batchID, archived)
	if err != nil {
		return revisionConflict("batch_state_unavailable")
	}
	checkpoint, err := cognitionoptimization.Load(root)
	if err != nil && !errors.Is(err, cognitionoptimization.ErrCheckpointNotFound) {
		return revisionConflict("batch_state_unavailable")
	}
	drift := facts.CodeDrift
	for _, receipt := range receipts {
		if receipt.IsRevision() {
			if receipt.BatchID == replacing {
				continue
			}
			draft := describeRevisionDraft(receipt)
			return revisionConflict("concurrent_batch: batch_id=" + draft.BatchID + " object_refs=" + strings.Join(draft.ObjectRefs, ","))
		}
		if receipt.BatchID == checkpoint.Checkpoint.CurrentBatchID {
			return revisionConflict("concurrent_batch")
		}
		for _, target := range receipt.Targets {
			if slices.Contains(drift.Stale, target.Path) || slices.Contains(drift.Missing, target.Path) ||
				slices.Contains(drift.Unbaselined, target.Path) || slices.Contains(drift.LineEndingOnly, target.Path) {
				return revisionConflict("concurrent_batch")
			}
		}
	}
	return nil
}

// Lets tests move unrelated source bytes between the two governance assessments.
var beforeRevisionProjectedGovernance = func(string) {}

// Validate the scope and the postimage using the same planner used by ordinary
// writes. The governor still sees the coherent on-disk Code Volume/Baseline
// pair while it reads the projected entries, relations and budgets from set.
// The transaction CAS replaces that pair with another coherent pair.
func validateRevisionProjection(root string, loaded *cognitionRepoCtx, facts *volumegovernance.Facts, projected *cognition.Set,
	receipt codebatch.Receipt, recovering bool) *Fail {
	before := loaded.set.Volumes[cognition.ScopeCode]
	after := projected.Volumes[cognition.ScopeCode]
	prior, next := strings.Split(string(before.Raw), "\n"), strings.Split(string(after.Raw), "\n")
	if len(prior) != len(next) {
		return revisionConflict("outside_description_fields")
	}
	targets := make(map[string]bool, len(receipt.Targets))
	for _, target := range receipt.Targets {
		if slices.Contains(facts.CodeDrift.Orphan, target.Path) || slices.Contains(facts.CodeDrift.Unbaselined, target.Path) {
			return revisionConflict("source_outside_index_scope: " + target.ObjectRef)
		}
		if reason := revisionSourceReason(root, loaded.bl, nil, target.Path, target.SourceSHA256); reason != "" {
			return revisionConflict(reason + ": " + target.ObjectRef)
		}
		old := cognitionObjectByRef(before, target.ObjectRef)
		newObject := cognitionObjectByRef(after, target.ObjectRef)
		issued, valid := index.ParseEntryLine(target.ExistingEntry, 1)
		if old == nil || newObject == nil || old.Entry == nil || newObject.Entry == nil || !valid ||
			(!recovering && old.CanonicalLine != target.ExistingEntry) ||
			newObject.Entry.Filename != issued.Filename || newObject.Entry.TagsRaw != issued.TagsRaw ||
			newObject.Entry.LineNo != old.Entry.LineNo {
			return revisionConflict("outside_description_fields: " + target.ObjectRef)
		}
		targets[target.Path] = true
		line := old.Entry.LineNo - 1
		_, _, oldTagEnd, oldTag := index.EntryTagSpan(prior[line])
		_, _, newTagEnd, newTag := index.EntryTagSpan(next[line])
		if !oldTag || !newTag || prior[line][:oldTagEnd] != next[line][:newTagEnd] ||
			strings.HasSuffix(prior[line], "\r") != strings.HasSuffix(next[line], "\r") {
			return revisionConflict("outside_description_fields: " + target.ObjectRef)
		}
		prior[line] = next[line]
	}
	if !slices.Equal(prior, next) {
		return revisionConflict("outside_description_fields")
	}
	beforeRevisionProjectedGovernance(root)
	projectedFacts, err := volumegovernance.Assess(root, loaded.cfg, projected)
	if err != nil {
		return revisionConflict("projected_governance_unavailable")
	}
	if !revisionFindingsEqual(facts.Findings, projectedFacts.Findings, targets) {
		return revisionConflict("unrelated_governance_changed")
	}
	return nil
}

func revisionFindingsEqual(before, after []volumegovernance.Finding, targets map[string]bool) bool {
	counts := map[volumegovernance.Finding]int{}
	for _, finding := range before {
		if finding.Domain != cognition.ScopeCode || !targets[finding.Target] {
			counts[finding]++
		}
	}
	for _, finding := range after {
		if finding.Domain != cognition.ScopeCode || !targets[finding.Target] {
			counts[finding]--
		}
	}
	for _, count := range counts {
		if count != 0 {
			return false
		}
	}
	return true
}

// Read both participants as one transaction stage before settling or writing
// either of them. An archived transaction is evidence of completion only.
func validateRevisionRecoveryPair(root string, recovery *atomicBatchRecovery) *Fail {
	if recovery == nil || recovery.RevisionBaselinePostSHA == "" {
		return nil
	}
	volume := recovery.Assets[0]
	volumeState, _, err := cognitiontxn.Classify(filepath.Join(root, filepath.FromSlash(volume.Path)),
		volume.PreSHA256, volume.PostSHA256, false)
	if err != nil || (volumeState != cognitiontxn.StatePreimage && volumeState != cognitiontxn.StatePostimage) {
		return revisionConflict("volume_recovery_conflict")
	}
	baselineState, _, err := cognitiontxn.Classify(filepath.Join(root, ".aoci", "baseline.json"),
		recovery.BaselinePreSHA, recovery.RevisionBaselinePostSHA, false)
	if err != nil || (baselineState != cognitiontxn.StatePreimage && baselineState != cognitiontxn.StatePostimage) {
		return revisionConflict("baseline_recovery_conflict")
	}
	if (recovery.archived || recovery.archivedTwin) &&
		(volumeState != cognitiontxn.StatePostimage || baselineState != cognitiontxn.StatePostimage) {
		return revisionConflict("archived_postimage_required")
	}
	if baselineState == cognitiontxn.StatePostimage && volumeState != cognitiontxn.StatePostimage {
		return revisionConflict("recovery_order_conflict")
	}
	return nil
}

func confirmArchivedRevision(root string, plan *atomicBatchPlan) *Fail {
	recovery := plan.volumePlan.recovery
	if fail := validateRevisionRecoveryPair(root, recovery); fail != nil {
		return fail
	}
	pending, err := cognitiontxn.Pending(root)
	if err != nil || len(pending) != 0 {
		return revisionConflict("recovery_or_formal_conflict")
	}
	volume := recovery.Assets[0]
	digest, err := afs.HashRegularFileInRoot(root, volume.Path)
	if err != nil || digest != volume.PostSHA256 || recoveryGuardMismatch(root, recovery) != "" {
		return revisionConflict("archived_postimage_required")
	}
	_, baselineSHA, err := volumeRecoveryBaselinePreimage(root)
	if err != nil || baselineSHA != recovery.RevisionBaselinePostSHA {
		return revisionConflict("archived_postimage_required")
	}
	return nil
}

type revisionBaselineWrite struct {
	preSHA  string
	postSHA string
	postRaw []byte
}

func planRevisionBaseline(root, assessedSHA string, target cognitionVolumeWriteTarget, recovery *atomicBatchRecovery) (*revisionBaselineWrite, *Fail) {
	state, exists, currentSHA, err := baseline.LoadWithDigest(root)
	if err != nil || !exists || currentSHA != assessedSHA {
		return nil, revisionConflict("baseline_preimage_changed")
	}
	preSHA, expectedPostSHA := currentSHA, ""
	if recovery != nil {
		preSHA, expectedPostSHA = recovery.BaselinePreSHA, recovery.RevisionBaselinePostSHA
		if expectedPostSHA == "" || (currentSHA != preSHA && currentSHA != expectedPostSHA) {
			return nil, revisionConflict("baseline_recovery_conflict")
		}
	}
	record := state.Files[target.Path]
	if currentSHA == expectedPostSHA {
		if record.SHA256 != target.PostSHA {
			return nil, revisionConflict("volume_baseline_mismatch")
		}
		return &revisionBaselineWrite{preSHA: preSHA, postSHA: expectedPostSHA}, nil
	}
	if record.SHA256 != target.PreSHA {
		return nil, revisionConflict("volume_baseline_mismatch")
	}
	fingerprint := baseline.HashBytes(target.Path, target.PostRaw)
	fingerprint.Role = record.Role
	baseline.UpdateOne(state, target.Path, fingerprint)
	data, err := baseline.MarshalExact(state)
	if err != nil {
		return nil, revisionConflict("baseline_projection_invalid")
	}
	nextSHA := codebatch.BytesSHA256(data)
	if expectedPostSHA != "" && nextSHA != expectedPostSHA {
		return nil, revisionConflict("baseline_recovery_conflict")
	}
	return &revisionBaselineWrite{preSHA: preSHA, postSHA: nextSHA, postRaw: data}, nil
}

// The existing Entries recovery receipt names both exact Baseline images.
// Unlike ordinary authoring, a revision changes only the Code Volume record.
func advanceRevisionBaseline(root string, volumePlan *cognitionVolumeBatchPlan, revision *revisionBaselineWrite) (bool, bool, string) {
	for rel, expected := range volumePlan.sourceFingerprints {
		if live, err := afs.HashRegularFileInRoot(root, rel); err != nil || live != expected.SHA256 {
			return false, false, revisionSourceMoved
		}
	}
	target := volumePlan.targets[0]
	if live, err := afs.HashRegularFileInRoot(root, target.Path); err != nil || live != target.PostSHA {
		return false, false, "targeted_revision_volume_postimage_changed"
	}
	path := filepath.Join(root, ".aoci", "baseline.json")
	if err := afs.SettlePendingAtomicWriteCAS(path); err != nil {
		return false, false, "targeted_revision_baseline_recovery_conflict"
	}
	_, current, err := volumeRecoveryBaselinePreimage(root)
	if err != nil {
		return false, false, "targeted_revision_baseline_unavailable"
	}
	if current == revision.postSHA {
		return true, false, "targeted_revision_baseline_confirmed"
	}
	if current != revision.preSHA || len(revision.postRaw) == 0 {
		return false, false, "targeted_revision_baseline_preimage_changed"
	}
	if err := afs.AtomicWriteCAS(path, revision.postRaw, revision.preSHA); err != nil {
		return false, false, "targeted_revision_baseline_cas_failed"
	}
	_, current, err = volumeRecoveryBaselinePreimage(root)
	if err != nil || current != revision.postSHA {
		return false, true, "targeted_revision_baseline_postimage_changed"
	}
	if live, err := afs.HashRegularFileInRoot(root, target.Path); err != nil || live != target.PostSHA {
		return false, true, "targeted_revision_volume_postimage_changed"
	}
	return true, true, "targeted_revision_baseline_advanced"
}
