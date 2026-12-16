package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// DshPluginEntry 是员工 DSH 上报的一个已装插件。只有名字、版本和几个标记，
// 不含安装来源的原文（可能带本机路径或私有地址），来源只记类别。
type DshPluginEntry struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Enabled    bool   `json:"enabled"`
	Official   bool   `json:"official"`
	SourceKind string `json:"source_kind"`
}

// DshPluginInstall 是装机清单里的一行，带上报设备和员工信息，给管理端看。
type DshPluginInstall struct {
	DshPluginEntry
	DeviceKey  string    `json:"-"`
	UserID     int64     `json:"user_id"`
	Username   string    `json:"username"`
	Department string    `json:"department"`
	ClientName string    `json:"client_name"`
	LastHost   string    `json:"last_host"`
	ReportedAt time.Time `json:"reported_at"`
}

// dshPluginInventoryRetention 之前的上报在下一次任何设备上报时顺手删掉，避免表无限增长。
const dshPluginInventoryRetention = 90 * 24 * time.Hour

// ReplaceDshPluginInventory 用这次上报整体替换该设备的已装插件清单。
// 设备按令牌族识别（刷新令牌不换族），没有族的令牌按令牌 id。
func (s *Store) ReplaceDshPluginInventory(ctx context.Context, tokenID, userID int64, items []DshPluginEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var family sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT family_id FROM access_tokens WHERE id = ? AND user_id = ?", tokenID, userID).Scan(&family)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	key := "t:" + strconv.FormatInt(tokenID, 10)
	if family.Valid && family.String != "" {
		key = "f:" + family.String
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM dsh_plugin_inventory WHERE device_key = ?", key); err != nil {
		return err
	}
	t := now()
	if len(items) > 0 {
		var q strings.Builder
		q.WriteString("INSERT INTO dsh_plugin_inventory (device_key, name, user_id, token_id, version, enabled, official, source_kind, reported_at) VALUES ")
		args := make([]any, 0, len(items)*9)
		for i, it := range items {
			if i > 0 {
				q.WriteString(",")
			}
			q.WriteString("(?,?,?,?,?,?,?,?,?)")
			args = append(args, key, it.Name, userID, tokenID, it.Version, it.Enabled, it.Official, it.SourceKind, t)
		}
		if _, err := tx.ExecContext(ctx, q.String(), args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// 清理过期上报不影响这次结果，失败也不报错。
	_, _ = s.db.ExecContext(ctx, "DELETE FROM dsh_plugin_inventory WHERE reported_at < ? LIMIT 1000", t.Add(-dshPluginInventoryRetention))
	return nil
}

// ListDshPluginInstalls 列出 since 之后上报过的装机记录；department 非空时只看这个部门的员工。
func (s *Store) ListDshPluginInstalls(ctx context.Context, since time.Time, department string) ([]*DshPluginInstall, error) {
	q := `SELECT i.device_key, i.name, i.version, i.enabled, i.official, i.source_kind, i.reported_at,
		i.user_id, u.username, u.department, COALESCE(t.client_name, ''), COALESCE(t.last_host, '')
		FROM dsh_plugin_inventory i
		JOIN users u ON u.id = i.user_id
		LEFT JOIN access_tokens t ON t.id = i.token_id
		WHERE i.reported_at >= ?`
	args := []any{since}
	if department != "" {
		q += " AND u.department = ?"
		args = append(args, department)
	}
	q += " ORDER BY i.name, u.username LIMIT 50000"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DshPluginInstall
	for rows.Next() {
		var it DshPluginInstall
		if err := rows.Scan(&it.DeviceKey, &it.Name, &it.Version, &it.Enabled, &it.Official, &it.SourceKind, &it.ReportedAt,
			&it.UserID, &it.Username, &it.Department, &it.ClientName, &it.LastHost); err != nil {
			return nil, err
		}
		out = append(out, &it)
	}
	return out, rows.Err()
}
