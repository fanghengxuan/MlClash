package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const atomicTransactionVersion = 1

var errAtomicTransactionInterrupted = errors.New("simulated atomic transaction interruption")

type atomicManifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type atomicManifest struct {
	Version    int                  `json:"version"`
	Generation string               `json:"generation"`
	Files      []atomicManifestFile `json:"files"`
}

type atomicTransactionFile struct {
	Path      string `json:"path"`
	Stage     string `json:"stage"`
	Backup    string `json:"backup,omitempty"`
	SHA256    string `json:"sha256"`
	OldSHA256 string `json:"oldSha256,omitempty"`
	Existed   bool   `json:"existed"`
	Mode      uint32 `json:"mode"`
}

type atomicTransaction struct {
	Version      int                     `json:"version"`
	ID           string                  `json:"id"`
	Decision     string                  `json:"decision"` // auto | rollback
	ManifestPath string                  `json:"manifestPath"`
	Files        []atomicTransactionFile `json:"files"`
}

type atomicTransactionHooks struct {
	afterJournal  func(*atomicTransaction) error
	beforePublish func(int, *atomicTransaction) error
	afterPublish  func(int, *atomicTransaction) error
}

func atomicManifestPath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".manifest.json")
}

func atomicDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func fileMatchesDigest(path, digest string) bool {
	got, _, err := atomicDigest(path)
	return err == nil && got == digest
}

func loadAtomicManifest(path string) (atomicManifest, error) {
	var manifest atomicManifest
	if err := readJSON(path, &manifest); err != nil {
		return manifest, err
	}
	if manifest.Version != atomicTransactionVersion || manifest.Generation == "" || len(manifest.Files) == 0 {
		return manifest, errors.New("原子发布 manifest 版本或内容无效")
	}
	return manifest, nil
}

// atomicManifestGeneration returns a committed generation only when every
// listed main/sidecar still matches the manifest. A live file changed during
// a transaction is therefore never mistaken for a complete generation.
func atomicManifestGeneration(path string) (string, bool, bool) {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	manifestPath := atomicManifestPath(path)
	if _, err := os.Stat(manifestPath); errors.Is(err, os.ErrNotExist) {
		return "", false, false
	} else if err != nil {
		return "", true, false
	}
	manifest, err := loadAtomicManifest(manifestPath)
	if err != nil {
		return "", true, false
	}
	if manifest.Files[0].Path != path {
		return "", true, false
	}
	for _, file := range manifest.Files {
		if !fileMatchesDigest(file.Path, file.SHA256) {
			return "", true, false
		}
	}
	return manifest.Generation, true, true
}

func ensureLegacyAtomicManifest(path string, sidecars []atomicSidecar) error {
	manifestPath := atomicManifestPath(path)
	if _, err := os.Stat(manifestPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	paths := []string{path}
	for _, sidecar := range sidecars {
		paths = append(paths, sidecar.path)
	}
	files := make([]atomicManifestFile, 0, len(paths))
	for _, p := range paths {
		digest, size, err := atomicDigest(p)
		if err != nil {
			// A partial legacy set has no committed generation to preserve.
			return nil
		}
		files = append(files, atomicManifestFile{Path: p, SHA256: digest, Size: size})
	}
	manifest := atomicManifest{
		Version:    atomicTransactionVersion,
		Generation: "legacy-" + randomToken(16),
		Files:      files,
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return writeFileAtomic(manifestPath, body, 0o600)
}

func newAtomicTransaction(path string, files []atomicTransactionFile) atomicTransaction {
	id := randomToken(16)
	return atomicTransaction{
		Version:      atomicTransactionVersion,
		ID:           id,
		Decision:     "auto",
		ManifestPath: atomicManifestPath(path),
		Files:        files,
	}
}

func transactionJournalPath(txn atomicTransaction) string {
	if len(txn.Files) == 0 {
		return ""
	}
	main := txn.Files[0].Path
	return filepath.Join(filepath.Dir(main), "."+filepath.Base(main)+".txn-"+txn.ID+".json")
}

func writeTransactionJournal(txn atomicTransaction) error {
	path := transactionJournalPath(txn)
	body, err := json.MarshalIndent(txn, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, body, 0o600)
}

func prepareAtomicTransaction(path string, body []byte, perm os.FileMode, legacyReady func() bool, prepare func(string) ([]atomicSidecar, error)) (atomicTransaction, []string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return atomicTransaction{}, nil, err
	}
	mainStage, err := stageAtomicFile(path, body, perm)
	if err != nil {
		return atomicTransaction{}, nil, err
	}
	cleanup := []string{mainStage}
	fail := func(err error) (atomicTransaction, []string, error) {
		for _, p := range cleanup {
			_ = os.Remove(p)
		}
		return atomicTransaction{}, nil, err
	}
	var extras []atomicSidecar
	if prepare != nil {
		extras, err = prepare(mainStage)
		if err != nil {
			return fail(err)
		}
	}
	if legacyReady == nil || legacyReady() {
		if err := ensureLegacyAtomicManifest(path, extras); err != nil {
			return fail(err)
		}
	}
	components := make([]atomicTransactionFile, 0, len(extras)+2)
	appendComponent := func(target, stage string, mode os.FileMode) error {
		digest, _, err := atomicDigest(stage)
		if err != nil {
			return err
		}
		oldDigest := ""
		existed := false
		if _, err := os.Stat(target); err == nil {
			existed = true
			oldDigest, _, err = atomicDigest(target)
			if err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		components = append(components, atomicTransactionFile{
			Path: target, Stage: stage, SHA256: digest, OldSHA256: oldDigest,
			Existed: existed, Mode: uint32(mode.Perm()),
		})
		return nil
	}
	if err := appendComponent(path, mainStage, perm); err != nil {
		return fail(err)
	}
	for _, sidecar := range extras {
		sidecar.path, err = filepath.Abs(sidecar.path)
		if err != nil {
			return fail(err)
		}
		stage, err := stageAtomicFile(sidecar.path, sidecar.body, sidecar.perm)
		if err != nil {
			return fail(err)
		}
		cleanup = append(cleanup, stage)
		if err := appendComponent(sidecar.path, stage, sidecar.perm); err != nil {
			return fail(err)
		}
	}
	manifestFiles := make([]atomicManifestFile, 0, len(components))
	for _, component := range components {
		_, size, err := atomicDigest(component.Stage)
		if err != nil {
			return fail(err)
		}
		manifestFiles = append(manifestFiles, atomicManifestFile{
			Path: component.Path, SHA256: component.SHA256, Size: size,
		})
	}
	manifest := atomicManifest{
		Version: atomicTransactionVersion, Generation: "txn-" + randomToken(16), Files: manifestFiles,
	}
	manifestBody, err := json.Marshal(manifest)
	if err != nil {
		return fail(err)
	}
	manifestPath := atomicManifestPath(path)
	manifestStage, err := stageAtomicFile(manifestPath, manifestBody, 0o600)
	if err != nil {
		return fail(err)
	}
	cleanup = append(cleanup, manifestStage)
	if err := appendComponent(manifestPath, manifestStage, 0o600); err != nil {
		return fail(err)
	}
	txn := newAtomicTransaction(path, components)
	return txn, cleanup, nil
}

func backupTransactionFiles(txn *atomicTransaction) error {
	for i := range txn.Files {
		file := &txn.Files[i]
		if !file.Existed {
			continue
		}
		backup, err := backupAtomicTarget(file.Stage, file.Path)
		if err != nil {
			return err
		}
		file.Backup = backup
	}
	return nil
}

func publishTransaction(txn *atomicTransaction, hooks atomicTransactionHooks) error {
	for i, file := range txn.Files {
		if hooks.beforePublish != nil {
			if err := hooks.beforePublish(i, txn); err != nil {
				return err
			}
		}
		if err := publishAtomicStage(file.Stage, file.Path); err != nil {
			return fmt.Errorf("发布第 %d 个事务文件失败：%w", i+1, err)
		}
		if hooks.afterPublish != nil {
			if err := hooks.afterPublish(i, txn); err != nil {
				return err
			}
		}
	}
	return nil
}

func cleanupTransaction(txn atomicTransaction) error {
	var cleanupErr error
	for _, file := range txn.Files {
		if file.Backup != "" {
			if err := os.Remove(file.Backup); err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		if err := os.Remove(file.Stage); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
		cleanupErr = errors.Join(cleanupErr, syncDirectory(filepath.Dir(file.Path)))
	}
	journal := transactionJournalPath(txn)
	if journal != "" {
		if err := os.Remove(journal); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
		cleanupErr = errors.Join(cleanupErr, syncDirectory(filepath.Dir(journal)))
	}
	return cleanupErr
}

func rollbackTransaction(txn atomicTransaction) error {
	var rollbackErr error
	for i := len(txn.Files) - 1; i >= 0; i-- {
		file := txn.Files[i]
		if file.Existed {
			if file.Backup == "" {
				rollbackErr = errors.Join(rollbackErr, fmt.Errorf("事务文件 %s 缺少备份", file.Path))
			} else if fileMatchesDigest(file.Path, file.OldSHA256) {
				if err := os.Remove(file.Backup); err != nil && !errors.Is(err, os.ErrNotExist) {
					rollbackErr = errors.Join(rollbackErr, err)
				}
			} else if err := os.Rename(file.Backup, file.Path); err != nil {
				rollbackErr = errors.Join(rollbackErr, err)
			} else {
				rollbackErr = errors.Join(rollbackErr, syncDirectory(filepath.Dir(file.Path)))
			}
		} else if err := os.Remove(file.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			rollbackErr = errors.Join(rollbackErr, err)
		}
		if err := os.Remove(file.Stage); err != nil && !errors.Is(err, os.ErrNotExist) {
			rollbackErr = errors.Join(rollbackErr, err)
		}
	}
	if err := os.Remove(transactionJournalPath(txn)); err != nil && !errors.Is(err, os.ErrNotExist) {
		rollbackErr = errors.Join(rollbackErr, err)
	}
	return rollbackErr
}

func recoverAtomicTransaction(txn atomicTransaction) error {
	if txn.Decision == "rollback" {
		return rollbackTransaction(txn)
	}
	canRollForward := true
	for _, file := range txn.Files {
		if fileMatchesDigest(file.Path, file.SHA256) || fileMatchesDigest(file.Stage, file.SHA256) {
			continue
		}
		canRollForward = false
		break
	}
	if !canRollForward {
		return rollbackTransaction(txn)
	}
	for _, file := range txn.Files {
		if fileMatchesDigest(file.Path, file.SHA256) {
			continue
		}
		if err := publishAtomicStage(file.Stage, file.Path); err != nil {
			return err
		}
	}
	return cleanupTransaction(txn)
}

func pathWithinRoot(root, path string) bool {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, pathAbs)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func validateTransactionPaths(txn atomicTransaction, root string) error {
	if txn.Version != atomicTransactionVersion || txn.ID == "" || len(txn.Files) == 0 {
		return errors.New("原子事务 journal 内容无效")
	}
	if txn.Decision != "auto" && txn.Decision != "rollback" {
		return errors.New("原子事务 journal 恢复决策无效")
	}
	if txn.ManifestPath != atomicManifestPath(txn.Files[0].Path) {
		return errors.New("原子事务 manifest 路径与主文件不匹配")
	}
	if txn.Files[len(txn.Files)-1].Path != txn.ManifestPath {
		return errors.New("原子事务 manifest 不是最后发布项")
	}
	paths := []string{txn.ManifestPath}
	for _, file := range txn.Files {
		paths = append(paths, file.Path, file.Stage)
		if file.Backup != "" {
			paths = append(paths, file.Backup)
		}
	}
	for _, path := range paths {
		if path == "" || !pathWithinRoot(root, path) {
			return fmt.Errorf("原子事务路径越界：%s", path)
		}
	}
	return nil
}

// recoverAtomicTransactions must run before the panel reads resources or starts
// its janitor. Auto transactions are completed when every new generation is
// still available; otherwise the previous generation is restored.
func recoverAtomicTransactions(root string) error {
	return withAtomicRecoveryLock(root, func() error {
		return recoverAtomicTransactionsLocked(root)
	})
}

func recoverAtomicTransactionsLocked(root string) error {
	var journals []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.Contains(entry.Name(), ".txn-") && strings.HasSuffix(entry.Name(), ".json") {
			journals = append(journals, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(journals)
	for _, path := range journals {
		var txn atomicTransaction
		if err := readJSON(path, &txn); err != nil {
			return fmt.Errorf("读取原子事务 %s 失败：%w", path, err)
		}
		if err := validateTransactionPaths(txn, root); err != nil {
			return fmt.Errorf("校验原子事务 %s 失败：%w", path, err)
		}
		if err := recoverAtomicTransaction(txn); err != nil {
			return fmt.Errorf("恢复原子事务 %s 失败：%w", path, err)
		}
	}
	return cleanupOrphanAtomicStages(root)
}

func cleanupOrphanAtomicStages(root string) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.Contains(entry.Name(), ".stage-") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if time.Since(info.ModTime()) < 24*time.Hour {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

func publishValidatedFileWithHooks(root, path string, body []byte, perm os.FileMode, legacyReady func() bool, prepare func(string) ([]atomicSidecar, error), hooks atomicTransactionHooks) error {
	return withAtomicRecoveryLock(root, func() error {
		txn, cleanup, err := prepareAtomicTransaction(path, body, perm, legacyReady, prepare)
		if err != nil {
			return err
		}
		defer func() {
			for _, p := range cleanup {
				_ = os.Remove(p)
			}
		}()
		if err := backupTransactionFiles(&txn); err != nil {
			_ = cleanupTransaction(txn)
			return err
		}
		if err := writeTransactionJournal(txn); err != nil {
			_ = cleanupTransaction(txn)
			return err
		}
		if hooks.afterJournal != nil {
			if err := hooks.afterJournal(&txn); err != nil {
				if errors.Is(err, errAtomicTransactionInterrupted) {
					cleanup = nil
				}
				return err
			}
		}
		if err := publishTransaction(&txn, hooks); err != nil {
			if errors.Is(err, errAtomicTransactionInterrupted) {
				cleanup = nil
				return err
			}
			txn.Decision = "rollback"
			if journalErr := writeTransactionJournal(txn); journalErr != nil {
				return errors.Join(err, journalErr)
			}
			return errors.Join(err, rollbackTransaction(txn))
		}
		if err := cleanupTransaction(txn); err != nil {
			return err
		}
		return nil
	})
}

func publishValidatedFile(root, path string, body []byte, perm os.FileMode, legacyReady func() bool, prepare func(string) ([]atomicSidecar, error)) error {
	return publishValidatedFileWithHooks(root, path, body, perm, legacyReady, prepare, atomicTransactionHooks{})
}
