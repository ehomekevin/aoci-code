// Persistent proof chain for completed Entries governance.
//
// An active transaction proves one write's pre/postimage and recovery ownership.
// A separate append-only receipt proves every completed transition after it.
// Receipts never authorize candidate replay or replace current Baseline/repository
// alignment checks.
package mcptools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	afs "github.com/aoci-spec/aoci-code/internal/fs"
	"github.com/aoci-spec/aoci-code/internal/jsonstrict"
)

const entriesGovernanceReceiptVersion = 1

type entriesGovernanceReceipt struct {
	Version         int      `json:"version"`
	ReceiptID       string   `json:"receipt_id"`
	Kind            string   `json:"kind"`
	TransactionID   string   `json:"transaction_id"`
	PreIndexSHA256  string   `json:"pre_index_sha256"`
	PostIndexSHA256 string   `json:"post_index_sha256"`
	Paths           []string `json:"paths"`
	CompletedAt     string   `json:"completed_at"`
	CodeBatchID     string   `json:"code_batch_id,omitempty"`
}

// EntriesGovernanceProof links an old transaction to the current index through
// completed Entries governance receipts.
type EntriesGovernanceProof struct {
	TransactionID      string
	PreIndexSHA256     string
	PostIndexSHA256    string
	CurrentIndexSHA256 string
	GovernanceReceipts []string
}

// EntriesZeroWriteGovernanceProof proves that a staged batch did not own the
// completed governance chain which moved its preimage to the current Index.
type EntriesZeroWriteGovernanceProof struct {
	StagedTransactionID string
	PreIndexSHA256      string
	CurrentIndexSHA256  string
	GovernanceReceipts  []string
}

func governanceReceiptID(receipt entriesGovernanceReceipt) string {
	payload, _ := json.Marshal(struct {
		Version         int      `json:"version"`
		Kind            string   `json:"kind"`
		TransactionID   string   `json:"transaction_id"`
		PreIndexSHA256  string   `json:"pre_index_sha256"`
		PostIndexSHA256 string   `json:"post_index_sha256"`
		Paths           []string `json:"paths"`
		CompletedAt     string   `json:"completed_at"`
		CodeBatchID     string   `json:"code_batch_id,omitempty"`
	}{
		Version: receipt.Version, Kind: receipt.Kind,
		TransactionID:  receipt.TransactionID,
		PreIndexSHA256: receipt.PreIndexSHA256, PostIndexSHA256: receipt.PostIndexSHA256,
		Paths: append([]string{}, receipt.Paths...), CompletedAt: receipt.CompletedAt,
		CodeBatchID: receipt.CodeBatchID,
	})
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

func governanceBytesSHA256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func governanceReceiptDirectory(root string) string {
	return filepath.Join(root, ".aoci", "governance")
}

func governanceReceiptPath(root, receiptID string) string {
	return filepath.Join(governanceReceiptDirectory(root), "entries-"+receiptID+".json")
}

func validateGovernanceReceipt(receipt entriesGovernanceReceipt) error {
	if receipt.Version != entriesGovernanceReceiptVersion || receipt.Kind != "entries" ||
		!validRecoverySHA256(receipt.ReceiptID) ||
		!validRecoverySHA256(receipt.TransactionID) ||
		!validRecoverySHA256(receipt.PreIndexSHA256) ||
		!validRecoverySHA256(receipt.PostIndexSHA256) ||
		receipt.PreIndexSHA256 == receipt.PostIndexSHA256 || len(receipt.Paths) == 0 ||
		(receipt.CodeBatchID != "" && !validRecoverySHA256(receipt.CodeBatchID)) {
		return fmt.Errorf("entries_governance_receipt_invalid")
	}
	if receipt.ReceiptID != governanceReceiptID(receipt) {
		return fmt.Errorf("entries_governance_receipt_id_mismatch")
	}
	if _, err := time.Parse(time.RFC3339Nano, receipt.CompletedAt); err != nil {
		return fmt.Errorf("entries_governance_receipt_timestamp_invalid: %w", err)
	}
	seen := map[string]bool{}
	for _, rel := range receipt.Paths {
		normalized, err := afs.NormalizeRelPath(rel)
		if err != nil || normalized != rel || seen[rel] {
			return fmt.Errorf("entries_governance_receipt_path_invalid_or_duplicate: %q", rel)
		}
		seen[rel] = true
	}
	return nil
}

func marshalGovernanceReceipt(receipt entriesGovernanceReceipt) ([]byte, error) {
	if err := validateGovernanceReceipt(receipt); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func decodeGovernanceReceipt(data []byte) (*entriesGovernanceReceipt, error) {
	if err := jsonstrict.RejectDuplicateKeysFold(data); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var receipt entriesGovernanceReceipt
	if err := decoder.Decode(&receipt); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("entries_governance_receipt_trailing_json")
	}
	if err := validateGovernanceReceipt(receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

func saveCompletedEntriesGovernanceReceipt(
	root string,
	plan *atomicBatchPlan,
	recovery *atomicBatchRecovery,
) (string, error) {
	if plan == nil {
		return "", fmt.Errorf("entries_governance_receipt_missing_plan")
	}
	preIndexSHA256 := plan.indexHash
	postIndexSHA256 := indexTextHash(plan.finalText)
	if recovery != nil {
		if recovery.BatchKey != plan.batchKey || (plan.volumePlan == nil && recovery.PostIndexSHA256 != plan.indexHash) {
			return "", fmt.Errorf("entries_governance_recovery_plan_mismatch")
		}
		preIndexSHA256 = recovery.PreIndexSHA256
		postIndexSHA256 = recovery.PostIndexSHA256
	}
	paths := append([]string{}, plan.rels...)
	if plan.volumePlan != nil {
		paths = append([]string{}, plan.volumePlan.volumePaths...)
	}
	receipt := entriesGovernanceReceipt{
		Version:         entriesGovernanceReceiptVersion,
		Kind:            "entries",
		TransactionID:   plan.batchKey,
		PreIndexSHA256:  preIndexSHA256,
		PostIndexSHA256: postIndexSHA256,
		Paths:           paths,
		CompletedAt:     time.Now().UTC().Format(time.RFC3339Nano),
	}
	if recovery != nil && recovery.RevisionBaselinePostSHA != "" {
		receipt.CodeBatchID = recovery.CodeBatchID
	}
	existingReceipts, err := loadAllEntriesGovernanceReceipts(root)
	if err != nil {
		return "", err
	}
	matchingReceiptID := ""
	for _, existing := range existingReceipts {
		if existing.TransactionID != receipt.TransactionID ||
			existing.PreIndexSHA256 != receipt.PreIndexSHA256 ||
			existing.PostIndexSHA256 != receipt.PostIndexSHA256 ||
			strings.Join(existing.Paths, "\x00") != strings.Join(receipt.Paths, "\x00") {
			continue
		}
		if matchingReceiptID != "" {
			return "", fmt.Errorf("entries_governance_receipt_duplicate_transition")
		}
		if existing.CodeBatchID != "" && existing.CodeBatchID != receipt.CodeBatchID {
			return "", fmt.Errorf("entries_governance_code_batch_conflict")
		}
		matchingReceiptID = existing.ReceiptID
	}
	if matchingReceiptID != "" {
		return matchingReceiptID, nil
	}
	receipt.ReceiptID = governanceReceiptID(receipt)
	data, err := marshalGovernanceReceipt(receipt)
	if err != nil {
		return "", err
	}
	path := governanceReceiptPath(root, receipt.ReceiptID)
	if existing, readErr := os.ReadFile(path); readErr == nil {
		existingReceipt, decodeErr := decodeGovernanceReceipt(existing)
		if decodeErr != nil || existingReceipt.ReceiptID != receipt.ReceiptID ||
			existingReceipt.TransactionID != receipt.TransactionID ||
			existingReceipt.PreIndexSHA256 != receipt.PreIndexSHA256 ||
			existingReceipt.PostIndexSHA256 != receipt.PostIndexSHA256 ||
			strings.Join(existingReceipt.Paths, "\x00") != strings.Join(receipt.Paths, "\x00") {
			return "", fmt.Errorf("entries_governance_receipt_conflict_or_corrupt")
		}
		return receipt.ReceiptID, nil
	} else if !os.IsNotExist(readErr) {
		return "", readErr
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := afs.AtomicWrite(path, data); err != nil {
		return "", err
	}
	return receipt.ReceiptID, nil
}

func loadAllEntriesGovernanceReceipts(root string) ([]entriesGovernanceReceipt, error) {
	entries, err := os.ReadDir(governanceReceiptDirectory(root))
	if os.IsNotExist(err) {
		return []entriesGovernanceReceipt{}, nil
	}
	if err != nil {
		return nil, err
	}
	receipts := make([]entriesGovernanceReceipt, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "entries-") ||
			!strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := ".aoci/governance/" + entry.Name()
		data, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if readErr != nil {
			return nil, fmt.Errorf("entries_governance_receipt_read: %s: %w", path, readErr)
		}
		receipt, decodeErr := decodeGovernanceReceipt(data)
		if decodeErr != nil || entry.Name() != "entries-"+receipt.ReceiptID+".json" {
			if decodeErr == nil {
				decodeErr = fmt.Errorf("entries_governance_receipt_filename_mismatch")
			}
			return nil, fmt.Errorf("entries_governance_receipt_invalid: %s: %w", path, decodeErr)
		}
		receipts = append(receipts, *receipt)
	}
	sort.Slice(receipts, func(i, j int) bool { return receipts[i].ReceiptID < receipts[j].ReceiptID })
	return receipts, nil
}

const entriesRecoveryHistory = ".aoci/transactions/history"

func archivedAtomicBatchRecoveryPath(root, batchKey string) string {
	return filepath.Join(root, filepath.FromSlash(entriesRecoveryHistory), "entries-"+batchKey+".json")
}

// archivedRevisionIDs distinguishes completed writes from drafts even after
// the Code Volume returns to an earlier digest. The index lock must be held.
func archivedRevisionIDs(root string) (map[string]struct{}, error) {
	if err := afs.CheckDirInRoot(root, entriesRecoveryHistory); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(entriesRecoveryHistory)))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	archived := make(map[string]struct{})
	var proofs map[string]entriesGovernanceReceipt
	for _, entry := range entries {
		name, jsonFile := strings.CutSuffix(entry.Name(), ".json")
		key, entriesReceipt := strings.CutPrefix(name, "entries-")
		if !jsonFile || !entriesReceipt || !validRecoverySHA256(key) {
			continue
		}
		recovery, err := loadArchivedEntriesRecovery(root, key)
		if err != nil {
			return nil, fmt.Errorf("entries_archive_invalid: %s", entry.Name())
		}
		if recovery.RevisionBaselinePostSHA != "" {
			if proofs == nil {
				receipts, err := loadAllEntriesGovernanceReceipts(root)
				if err != nil {
					return nil, fmt.Errorf("entries_archive_completion_unavailable: %w", err)
				}
				proofs = make(map[string]entriesGovernanceReceipt, len(receipts))
				for _, proof := range receipts {
					if _, duplicate := proofs[proof.TransactionID]; duplicate {
						return nil, fmt.Errorf("entries_archive_completion_ambiguous: %s", entry.Name())
					}
					proofs[proof.TransactionID] = proof
				}
			}
			proof := proofs[key]
			if proof.PreIndexSHA256 != recovery.PreIndexSHA256 || proof.PostIndexSHA256 != recovery.PostIndexSHA256 ||
				(proof.CodeBatchID != "" && proof.CodeBatchID != recovery.CodeBatchID) {
				return nil, fmt.Errorf("entries_archive_completion_unproven: %s", entry.Name())
			}
			archived[recovery.CodeBatchID] = struct{}{}
		}
	}
	return archived, nil
}

func loadEntriesRecoveryIncludingArchive(root, batchKey string) (*atomicBatchRecovery, error) {
	recovery, err := loadAtomicBatchRecovery(root, batchKey)
	if os.IsNotExist(err) {
		return loadArchivedEntriesRecovery(root, batchKey)
	}
	if err != nil || recovery.RevisionBaselinePostSHA == "" {
		return recovery, err
	}
	archived, err := loadArchivedEntriesRecovery(root, batchKey)
	if os.IsNotExist(err) {
		return recovery, nil
	}
	if err != nil {
		return nil, err
	}
	archived.archived = false
	if !reflect.DeepEqual(recovery, archived) {
		return nil, fmt.Errorf("entries_recovery_archive_conflict")
	}
	recovery.archivedTwin = true
	return recovery, nil
}

func loadArchivedEntriesRecovery(root, batchKey string) (*atomicBatchRecovery, error) {
	path := archivedAtomicBatchRecoveryPath(root, batchKey)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("entries_recovery_archive_not_regular")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		return nil, readErr
	}
	recovery, err := decodeAtomicBatchRecovery(data, batchKey)
	if err == nil {
		recovery.archived = true
	}
	return recovery, err
}

func archiveAtomicBatchRecoveryByKey(root, batchKey string) (string, string, error) {
	activePath := atomicBatchRecoveryPath(root, batchKey)
	archivePath := archivedAtomicBatchRecoveryPath(root, batchKey)
	data, readErr := os.ReadFile(activePath)
	if os.IsNotExist(readErr) {
		data, readErr = os.ReadFile(archivePath)
		if readErr != nil {
			return "", "", readErr
		}
		if _, err := loadEntriesRecoveryIncludingArchive(root, batchKey); err != nil {
			return "", "", err
		}
		rel, err := filepath.Rel(root, archivePath)
		if err != nil {
			return "", "", err
		}
		return filepath.ToSlash(rel), governanceBytesSHA256(data), nil
	}
	if readErr != nil {
		return "", "", readErr
	}
	if _, err := loadAtomicBatchRecovery(root, batchKey); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		return "", "", err
	}
	if existing, err := os.ReadFile(archivePath); err == nil {
		if !bytes.Equal(existing, data) {
			return "", "", fmt.Errorf("entries_recovery_archive_conflict")
		}
	} else if os.IsNotExist(err) {
		if err := afs.AtomicWrite(archivePath, data); err != nil {
			return "", "", err
		}
	} else {
		return "", "", err
	}
	if err := os.Remove(activePath); err != nil && !os.IsNotExist(err) {
		return "", "", err
	}
	rel, err := filepath.Rel(root, archivePath)
	if err != nil {
		return "", "", err
	}
	return filepath.ToSlash(rel), governanceBytesSHA256(data), nil
}
