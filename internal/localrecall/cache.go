package localrecall

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"teda/internal/recall"
)

// VectorCache 使用 SQLite 仅保存引用关系与追溯元数据，向量文件落盘于可清空重建的本地目录。
type VectorCache struct {
	dbPath     string
	vectorsDir string
	db         *sql.DB
	mu         sync.Mutex
}

type VectorKey struct {
	PartitionKey, EntryID, EntryRevision, EntryKind       string
	DocSHA256, ModelID, ModelSHA256, TemplateVersion      string
	AuthRevision, CatalogRevision, SubjectID, ScopeDigest string
	Dim                                                   int
}

func openVectorCache(dataDir string) (*VectorCache, error) {
	vectorsDir := filepath.Join(dataDir, "cache", "vectors")
	if err := os.MkdirAll(vectorsDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建向量缓存目录失败: %w", err)
	}
	dbPath := filepath.Join(dataDir, "relations.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开语义索引关系库失败: %w", err)
	}
	db.SetMaxOpenConns(1)
	const schema = `
		PRAGMA journal_mode=WAL;
		PRAGMA busy_timeout=5000;
		CREATE TABLE IF NOT EXISTS index_refs (
			partition_key TEXT NOT NULL, entry_id TEXT NOT NULL, entry_revision TEXT NOT NULL,
			entry_kind TEXT NOT NULL, doc_sha256 TEXT NOT NULL, model_id TEXT NOT NULL,
			model_sha256 TEXT NOT NULL, template_version TEXT NOT NULL, auth_revision TEXT NOT NULL,
			catalog_revision TEXT NOT NULL, subject_id TEXT NOT NULL, scope_digest TEXT NOT NULL,
			vector_rel_path TEXT NOT NULL, vector_crc32 INTEGER NOT NULL, dim INTEGER NOT NULL,
			updated_at TEXT NOT NULL, PRIMARY KEY (partition_key, entry_id)
		);
		CREATE INDEX IF NOT EXISTS idx_index_refs_model ON index_refs(model_id, model_sha256, template_version);`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化语义索引关系表失败: %w", err)
	}
	return &VectorCache{dbPath: dbPath, vectorsDir: vectorsDir, db: db}, nil
}

func (c *VectorCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil
	}
	err := c.db.Close()
	c.db = nil
	return err
}

// BuildPartitionKey 按授权主体、用途、可见范围、授权修订和允许条目集合构造隔离分区键。
func BuildPartitionKey(snap recall.Snapshot) (string, string) {
	scopePairs := sortedMapPairs(snap.Grant.Scope)
	scopeJSON, _ := json.Marshal(scopePairs)
	scopeDigest := sha256HexString(string(scopeJSON))

	raw, _ := json.Marshal(struct {
		AuthRevision         string   `json:"auth_revision"`
		SubjectID            string   `json:"subject_id"`
		AllowedPurposes      []string `json:"allowed_purposes"`
		Scope                []string `json:"scope"`
		TrustSnapshotEntries bool     `json:"trust_snapshot_entries"`
		AllowedEntryIDs      []string `json:"allowed_entry_ids"`
	}{
		AuthRevision:         strings.TrimSpace(snap.Revision.AuthRevision),
		SubjectID:            strings.TrimSpace(snap.Grant.SubjectID),
		AllowedPurposes:      dedupSorted(snap.Grant.AllowedPurposes),
		Scope:                scopePairs,
		TrustSnapshotEntries: snap.Grant.TrustSnapshotEntries,
		AllowedEntryIDs:      dedupSorted(snap.Grant.AllowedEntryIDs),
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), scopeDigest
}

func (c *VectorCache) Get(ctx context.Context, key VectorKey) ([]float32, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil, false, nil
	}
	var relPath string
	var storedCRC int64
	err := c.db.QueryRowContext(ctx, `
		SELECT vector_rel_path, vector_crc32 FROM index_refs
		WHERE partition_key=? AND entry_id=? AND entry_revision=? AND entry_kind=?
		  AND doc_sha256=? AND model_id=? AND model_sha256=? AND template_version=?
		  AND auth_revision=? AND subject_id=? AND scope_digest=? AND dim=?`,
		key.PartitionKey, key.EntryID, key.EntryRevision, key.EntryKind,
		key.DocSHA256, key.ModelID, key.ModelSHA256, key.TemplateVersion,
		key.AuthRevision, key.SubjectID, key.ScopeDigest, key.Dim,
	).Scan(&relPath, &storedCRC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("查询语义索引引用失败: %w", err)
	}
	absPath, ok := c.vectorPath(relPath)
	if !ok {
		return nil, false, nil
	}
	vec, ok := readVectorFile(absPath, key.Dim, uint32(storedCRC))
	return vec, ok, nil
}

func (c *VectorCache) Put(ctx context.Context, key VectorKey, vec []float32) error {
	if len(vec) != key.Dim {
		return fmt.Errorf("向量维度不匹配（期望 %d，实际 %d）", key.Dim, len(vec))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return errors.New("语义索引关系库已关闭")
	}
	var prevRelPath string
	_ = c.db.QueryRowContext(ctx,
		`SELECT vector_rel_path FROM index_refs WHERE partition_key=? AND entry_id=?`,
		key.PartitionKey, key.EntryID,
	).Scan(&prevRelPath)

	relPath := sha256HexString(strings.Join([]string{
		key.PartitionKey, key.EntryID, key.EntryRevision, key.EntryKind,
		key.DocSHA256, key.ModelID, key.ModelSHA256, key.TemplateVersion,
	}, "|")) + ".vec"
	absPath, ok := c.vectorPath(relPath)
	if !ok {
		return errors.New("向量缓存路径越界")
	}
	crc, err := writeVectorFileAtomic(absPath, vec)
	if err != nil {
		return err
	}
	_, err = c.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO index_refs (
			partition_key, entry_id, entry_revision, entry_kind, doc_sha256,
			model_id, model_sha256, template_version, auth_revision, catalog_revision,
			subject_id, scope_digest, vector_rel_path, vector_crc32, dim, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key.PartitionKey, key.EntryID, key.EntryRevision, key.EntryKind, key.DocSHA256,
		key.ModelID, key.ModelSHA256, key.TemplateVersion, key.AuthRevision, key.CatalogRevision,
		key.SubjectID, key.ScopeDigest, relPath, int64(crc), key.Dim, time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("写入语义索引引用失败: %w", err)
	}
	if prevRelPath != "" && prevRelPath != relPath {
		if oldAbs, valid := c.vectorPath(prevRelPath); valid {
			_ = os.Remove(oldAbs)
		}
	}
	return nil
}

func (c *VectorCache) Clear(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db != nil {
		if _, err := c.db.ExecContext(ctx, `DELETE FROM index_refs`); err != nil {
			return fmt.Errorf("清空语义索引引用失败: %w", err)
		}
	}
	if err := os.RemoveAll(c.vectorsDir); err != nil {
		return fmt.Errorf("删除向量缓存目录失败: %w", err)
	}
	return os.MkdirAll(c.vectorsDir, 0o700)
}

func (c *VectorCache) Stats(ctx context.Context) (CacheStats, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := CacheStats{CacheDir: c.vectorsDir, DBPath: c.dbPath}
	if c.db != nil {
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM index_refs`).Scan(&st.RefCount); err != nil {
			return st, fmt.Errorf("统计语义索引引用失败: %w", err)
		}
	}
	entries, _ := os.ReadDir(c.vectorsDir)
	for _, d := range entries {
		if d.IsDir() || filepath.Ext(d.Name()) != ".vec" {
			continue
		}
		if info, err := d.Info(); err == nil {
			st.VectorFileCount++
			st.CacheBytes += info.Size()
		}
	}
	return st, nil
}

func (c *VectorCache) vectorPath(name string) (string, bool) {
	if name == "" || filepath.Base(name) != name || !strings.HasSuffix(name, ".vec") {
		return "", false
	}
	return filepath.Join(c.vectorsDir, name), true
}

func writeVectorFileAtomic(path string, vec []float32) (uint32, error) {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	crc := crc32.ChecksumIEEE(buf)
	if err := writeFileAtomic(path, 0o600, func(w io.Writer) error {
		_, err := w.Write(buf)
		return err
	}); err != nil {
		return 0, fmt.Errorf("写入向量缓存文件失败: %w", err)
	}
	return crc, nil
}

func readVectorFile(path string, expectedDim int, expectedCRC uint32) ([]float32, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) != expectedDim*4 || crc32.ChecksumIEEE(data) != expectedCRC {
		return nil, false
	}
	out := make([]float32, expectedDim)
	for i := range expectedDim {
		v := math.Float32frombits(binary.LittleEndian.Uint32(data[i*4:]))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

func dedupSorted(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func sortedMapPairs(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return out
}
