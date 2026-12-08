package mcptools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoci-spec/aoci-code/internal/cognition"
	"github.com/aoci-spec/aoci-code/internal/index"
)

// A passing Attestation of a partial scope proves that scope only: the
// top-level model_full_cognition_reliable line says false, as the receipt
// beside it does (audit G3-05: it said true).
func TestOverviewPartialScopeNeverReadsAsFullCognition(t *testing.T) {
	verifyPartialScope(t, cognition.ScopeCode)
}

func TestDirectoryOverviewAttestsOnlyMatchingEntries(t *testing.T) {
	verifyPartialScope(t, "dir:pkg/mod001")
}

func verifyPartialScope(t *testing.T, scope string) {
	t.Helper()
	root, client := deltaVolumesFixture(t, 12)
	if strings.HasPrefix(scope, "dir:") {
		body := callVolumeTool(t, client, "aoci_overview", map[string]any{"scope": scope})
		if !strings.Contains(body, "file010.go[") || !strings.Contains(body, "file011.go[") || strings.Contains(body, "file009.go[") {
			t.Fatalf("wrong directory body: %s", body)
		}
	}
	session := newCognitionRefreshSession()
	resText(t, sessionOverview(t, root, session, "first", overviewIn{Scope: scope}))
	loaded, fail := loadCognitionCtx(root)
	if fail != nil {
		t.Fatal(fail.Msg)
	}
	view, err := loaded.set.Scope(scope)
	if err != nil {
		t.Fatal(err)
	}
	body, sequence, err := buildVolumeOverviewBody(view)
	if err != nil {
		t.Fatal(err)
	}
	framed := frameOverviewBody(root, view.EffectiveScope, view.ScopeIdentity, view.ObjectCount, body)
	report := completeAttestation(buildOverviewChallenge(view.ScopeIdentity, sequence), view.ObjectCount, volumeScopeBytes(view)/3)
	encoded, err := json.Marshal(map[string]any{"scope": scope, "model_cognition_attestation": attestationMap(t, report),
		"host_delivery_confirmation": map[string]any{"version": overviewDeliveryReceiptV1, "body_sha256": framed.Receipt.BodySHA256,
			"body_bytes": framed.Receipt.BodyUTF8Bytes, "end_marker_observed": true}})
	if err != nil {
		t.Fatal(err)
	}
	var proof overviewIn
	if err := json.Unmarshal(encoded, &proof); err != nil {
		t.Fatal(err)
	}
	out := resText(t, sessionOverview(t, root, session, "first", proof))
	if !strings.Contains(out, "cognition_level: 4") {
		t.Fatalf("fixture: the scoped Attestation must pass:\n%s", out)
	}
	if !strings.Contains(out, "model_full_cognition_reliable: false") || strings.Contains(out, "model_full_cognition_reliable: true") {
		t.Fatalf("a partial scope must never read as full cognition:\n%s", out)
	}
	code := checkpointV2ForTest(t, root, session, "first", overviewIn{Scope: scope})
	if !code.CognitionStateV2.StrictAttestationVerified || !code.CognitionStateV2.DeliveryVerified ||
		!code.Assessment.Receipt.ModelScopeReliable || code.CognitionStateV2.CurrentSystemCognitionReliable {
		t.Fatalf("a checkpoint must keep the scope proof without extending it to the system: %+v", code)
	}
	if strings.HasPrefix(scope, "dir:") {
		sibling := checkpointV2ForTest(t, root, session, "first", overviewIn{Scope: "dir:pkg/mod000"})
		if sibling.CognitionStateV2.StrictAttestationVerified || sibling.Assessment.Receipt.ModelScopeReliable {
			t.Fatalf("sibling borrowed directory proof: %+v", sibling)
		}
	}
	all := checkpointV2ForTest(t, root, session, "first", overviewIn{Scope: cognition.ScopeAll})
	if all.CognitionStateV2.DeliveryVerified || all.Assessment.Receipt.ModelFullReliable {
		t.Fatalf("a whole-scope checkpoint borrowed the Code scope's proof: %+v", all)
	}
}

// Reconstruct the Challenge from the delivered legacy projection without
// access to the full index or to the checkout that produced its headers.
func TestHistoricalDirectoryOverviewAttestsFromDeliveredBody(t *testing.T) {
	root := buildVolumeRepo(t, true, false)
	const scope = "dir:apps/web"
	oldIndex := cognition.CodeVolumeMarker + "\n===/old/machine/checkout/===\n" + fixtureEntryLine("main.go") +
		"\n===/old/machine/checkout/apps/web/===\n" + fixtureEntryLine("AGENTS.md") +
		"\nnested/" + fixtureEntryLine("main.go") + "\n"
	indexPath := filepath.Join(root, "aoci.code.txt")
	if err := os.WriteFile(indexPath, []byte(oldIndex), 0644); err != nil {
		t.Fatal(err)
	}
	client := connectMCPClient(t, root)
	delivery := callVolumeTool(t, client, "aoci_overview", map[string]any{"scope": scope})
	_, code, found := strings.Cut(delivery, "\n"+cognition.CodeVolumeMarker+"\n")
	if !found {
		t.Fatal("Code Volume missing from delivered overview")
	}
	code, _, _ = strings.Cut(code, "\n"+"<<<AOCI_OVERVIEW_BODY_END/v1 scope="+scope+">>>")
	doc, _ := index.Parse(code)
	index.ResolveRelPaths(doc, "/unrelated/reader")
	var sequence []overviewChallengeTarget
	for _, sec := range doc.Sections {
		for _, e := range sec.Entries {
			sequence = append(sequence, overviewChallengeTarget{ObjectIdentity: "code:" + e.RelPath, Tag: e.TagsRaw, CoreF: e.F})
		}
	}
	if len(sequence) != 2 || sequence[0].ObjectIdentity != "code:apps/web/AGENTS.md" || sequence[1].ObjectIdentity != "code:apps/web/nested/main.go" {
		t.Fatalf("identities decoded from delivered directory: %+v", sequence)
	}
	if strings.Contains(code, "/old/machine/") {
		t.Fatal("projected Code Volume contains a historical checkout path")
	}
	challenge := buildOverviewChallenge(overviewMetadataValue(t, delivery, "challenge_index_sha256"), sequence)
	if challenge.EntrySequenceSHA256 != overviewMetadataValue(t, delivery, "challenge_entry_sequence_sha256") {
		t.Fatal("delivered directory does not reproduce the server's sequence")
	}
	report := completeAttestation(challenge, len(sequence), mustOverviewInt(t, delivery, "estimated_tokens"))
	out := callVolumeTool(t, client, "aoci_overview", map[string]any{"scope": scope,
		"host_delivery_confirmation": hostConfirmationFromOverview(t, delivery), "model_cognition_attestation": attestationMap(t, report)})
	if overviewMetadataValue(t, out, "model_attestation") != "pass" || overviewMetadataValue(t, out, "model_full_cognition_reliable") != "false" {
		t.Fatal(out)
	}
	if data, err := os.ReadFile(indexPath); err != nil || string(data) != oldIndex {
		t.Fatal("directory overview modified the historical Code Volume", err)
	}
}
