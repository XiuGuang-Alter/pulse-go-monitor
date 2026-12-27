package pulse

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

func OpenStore(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("数据库路径不能为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	fail := func(err error) (*Store, error) {
		db.Close()
		return nil, err
	}
	_, err = db.Exec(`PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL;`)
	if err != nil {
		return fail(err)
	}
	if err = migrateStore(context.Background(), db); err != nil {
		return fail(err)
	}
	if _, err = db.Exec("DELETE FROM checks WHERE checked_at<?", time.Now().Add(-retentionWindow).UnixMilli()); err != nil {
		return fail(err)
	}
	if _, err = db.Exec("DELETE FROM alert_events WHERE occurred_at<?", time.Now().Add(-retentionWindow).UnixMilli()); err != nil {
		return fail(err)
	}
	return s, nil
}
func (s *Store) Close() error { return s.db.Close() }

const targetColumns = `id,name,url,interval_seconds,timeout_seconds,enabled,created_at,next_check_at,version,rules`
const checkColumns = `id,target_id,input_url,final_url,status_code,duration_ms,kind,detail,checked_at,total_duration_ms,config_version,rules_snapshot,error_category`

type rowScanner interface{ Scan(...any) error }

func scanTarget(row rowScanner) (Target, error) {
	var t Target
	var rules string
	err := row.Scan(
		&t.ID, &t.Name, &t.URL,
		&t.IntervalSeconds, &t.TimeoutSeconds, &t.Enabled,
		&t.CreatedAt, &t.NextCheckAt, &t.Version, &rules,
	)
	t.Rules = json.RawMessage(rules)
	var configured CheckRules
	if err == nil {
		if e := json.Unmarshal(t.Rules, &configured); e != nil {
			return Target{}, fmt.Errorf("数据库规则格式无效")
		}
		for _, rule := range configured.JSONEquals {
			t.RuleValuesJSON = append(t.RuleValuesJSON, string(rule.Equals))
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return t, err
}
func (s *Store) GetTarget(ctx context.Context, id int64) (Target, error) {
	return scanTarget(s.db.QueryRowContext(ctx, "SELECT "+targetColumns+" FROM targets WHERE id=?", id))
}

func insertTarget(ctx context.Context, tx *sql.Tx, in TargetInput, now int64) (sql.Result, error) {
	rules := string(in.Rules)
	if rules == "" {
		rules = "{}"
	}
	return tx.ExecContext(
		ctx,
		`INSERT INTO targets(name,url,interval_seconds,timeout_seconds,enabled,created_at,next_check_at,rules) VALUES(?,?,?,?,?,?,?,?)`,
		in.Name, in.URL, in.IntervalSeconds, in.TimeoutSeconds,
		in.Enabled, now, now, rules,
	)
}

func requireTarget(ctx context.Context, tx *sql.Tx, id int64) error {
	var exists int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM targets WHERE id=?", id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Store) SaveTarget(ctx context.Context, id int64, in TargetInput) (Target, error) {
	keepRules := id != 0 && len(in.Rules) == 0
	if err := validateTarget(&in); err != nil {
		return Target{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Target{}, err
	}
	defer tx.Rollback()
	if keepRules {
		var previous string
		if err = tx.QueryRowContext(ctx, "SELECT rules FROM targets WHERE id=?", id).Scan(&previous); errors.Is(err, sql.ErrNoRows) {
			return Target{}, ErrNotFound
		} else if err != nil {
			return Target{}, err
		}
		rules, _ := parseRules(json.RawMessage(previous))
		in.Rules, _ = json.Marshal(rules)
	}
	changedAt := time.Now()
	now := changedAt.UnixMilli()
	if id == 0 {
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM targets").Scan(&count); err != nil {
			return Target{}, err
		}
		if count >= 100 {
			return Target{}, ErrLimit
		}
		result, e := insertTarget(ctx, tx, in, now)
		if e != nil {
			return Target{}, e
		}
		id, err = result.LastInsertId()
		if err != nil {
			return Target{}, err
		}
	} else {
		result, e := tx.ExecContext(
			ctx,
			`UPDATE targets SET name=?,url=?,interval_seconds=?,timeout_seconds=?,enabled=?,next_check_at=?,rules=?,version=version+1 WHERE id=?`,
			in.Name, in.URL, in.IntervalSeconds, in.TimeoutSeconds,
			in.Enabled, now, string(in.Rules), id,
		)
		if e != nil {
			return Target{}, e
		}
		n, _ := result.RowsAffected()
		if n == 0 {
			return Target{}, ErrNotFound
		}
		reason := "configuration_changed"
		if !in.Enabled {
			reason = "paused"
		}
		if err = interruptTargetIncident(ctx, tx, id, reason, changedAt); err != nil {
			return Target{}, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM alert_states WHERE target_id=?", id); err != nil {
			return Target{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Target{}, err
	}
	return s.GetTarget(ctx, id)
}
func (s *Store) DeleteTarget(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM targets WHERE id=?", id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
func (s *Store) targets(ctx context.Context, order string) ([]Target, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+targetColumns+" FROM targets "+order)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Target{}
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *Store) ListTargets(ctx context.Context) ([]Target, error) {
	targets, err := s.targets(ctx, "ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	indices := map[int64]int{}
	for i, t := range targets {
		indices[t.ID] = i
	}
	cutoff := time.Now().Add(-retentionWindow).UnixMilli()
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT c.`+strings.ReplaceAll(checkColumns, ",", ",c.")+
			` FROM targets t JOIN checks c ON c.id=(SELECT id FROM checks INDEXED BY checks_target_id WHERE target_id=t.id AND checked_at>=? ORDER BY id DESC LIMIT 1)`,
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		r, e := scanCheck(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		if idx, ok := indices[r.TargetID]; ok {
			targets[idx].Latest = &r
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = s.db.QueryContext(
		ctx,
		`SELECT target_id,COUNT(*),COALESCE(SUM(CASE WHEN kind='ok' THEN 1 ELSE 0 END),0),COALESCE(AVG(duration_ms),0) FROM checks WHERE checked_at>=? GROUP BY target_id`,
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var stats SampleStats
		if err = rows.Scan(&id, &stats.Samples, &stats.Successes, &stats.AverageMS); err != nil {
			return nil, err
		}
		if stats.Samples > 0 {
			stats.Availability = 100 * float64(stats.Successes) / float64(stats.Samples)
		}
		if idx, ok := indices[id]; ok {
			targets[idx].Stats = stats
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return targets, nil
}
func (s *Store) RecordCheck(ctx context.Context, t Target, r Result, checkedAt time.Time) error {
	_, err := s.recordCheck(ctx, t, r, checkedAt)
	return err
}

// The boolean reports whether a committed result belongs to the enabled
// configuration. Historical checks can still be saved after an edit or pause.
func (s *Store) recordCheck(ctx context.Context, t Target, r Result, checkedAt time.Time, options ...*alertCheckOptions) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = requireTarget(ctx, tx, t.ID); err != nil {
		return false, err
	}
	var total any
	if r.durationMeasured || r.TotalDuration > 0 {
		total = float64(r.TotalDuration) / float64(time.Millisecond)
	}
	rules := t.Rules
	if len(rules) == 0 {
		rules = json.RawMessage(`{}`)
	}
	inserted, err := tx.ExecContext(
		ctx,
		`INSERT INTO checks(target_id,input_url,final_url,status_code,duration_ms,kind,detail,checked_at,total_duration_ms,config_version,rules_snapshot,error_category) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.URL, r.URL, r.StatusCode,
		float64(r.Duration)/float64(time.Millisecond),
		r.Kind, r.Detail, checkedAt.UnixMilli(),
		total, t.Version, string(rules),
		normalizedErrorCategory(r.Kind, r.StatusCode, r.ErrorCategory),
	)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(
		ctx,
		`DELETE FROM checks WHERE target_id=? AND (checked_at<? OR id NOT IN (SELECT id FROM checks WHERE target_id=? ORDER BY id DESC LIMIT ?))`,
		t.ID, time.Now().Add(-retentionWindow).UnixMilli(),
		t.ID, maxCheckRecords,
	)
	if err != nil {
		return false, err
	}
	updated, err := tx.ExecContext(
		ctx,
		`UPDATE targets SET next_check_at=? WHERE id=? AND version=?`,
		time.Now().Add(time.Duration(t.IntervalSeconds)*time.Second).UnixMilli(),
		t.ID, t.Version,
	)
	if err != nil {
		return false, err
	}
	rows, err := updated.RowsAffected()
	if err != nil {
		return false, err
	}
	if err = recordDaily(ctx, tx, t.ID, r, checkedAt, time.Now()); err != nil {
		return false, err
	}
	var event *AlertEvent
	if len(options) > 0 {
		if err = pruneExpiredIncidents(ctx, tx, time.Now()); err != nil {
			return false, err
		}
		if t.Enabled && rows == 1 {
			checkID, e := inserted.LastInsertId()
			if e != nil {
				return false, e
			}
			completedAt := options[0].completedAt
			if completedAt.IsZero() {
				completedAt = time.Now()
			}
			event, err = recordAlertTx(ctx, tx, t, r, checkID, completedAt, options[0])
			if err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if len(options) > 0 {
		options[0].event = event
	}
	return t.Enabled && rows == 1, nil
}
func (s *Store) History(ctx context.Context, id int64, limit int, before int64) ([]CheckRecord, error) {
	if limit < 1 || limit > 200 || before < 0 {
		return nil, fmt.Errorf("%w：limit为1–200，before_id不可为负", ErrValidation)
	}
	if _, err := s.GetTarget(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT `+checkColumns+` FROM checks INDEXED BY checks_target_id WHERE target_id=? AND checked_at>=? AND (?=0 OR id<?) ORDER BY id DESC LIMIT ?`,
		id, time.Now().Add(-retentionWindow).UnixMilli(),
		before, before, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CheckRecord{}
	for rows.Next() {
		r, e := scanCheck(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func scanCheck(row rowScanner) (CheckRecord, error) {
	var r CheckRecord
	var snapshot, category sql.NullString
	err := row.Scan(
		&r.ID, &r.TargetID, &r.InputURL, &r.FinalURL,
		&r.StatusCode, &r.DurationMS, &r.Kind, &r.Detail,
		&r.CheckedAt, &r.TotalDurationMS, &r.ConfigVersion,
		&snapshot, &category,
	)
	if snapshot.Valid {
		r.RulesSnapshot = json.RawMessage(snapshot.String)
	}
	r.ErrorCategory = normalizedErrorCategory(r.Kind, r.StatusCode, category.String)
	return r, err
}

// ErrorCategories counts failed samples in the currently retained detail range.
// Daily rollups are deliberately excluded because evicted detail has no category.
func (s *Store) ErrorCategories(ctx context.Context, id int64) (map[string]int, error) {
	if _, err := s.GetTarget(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT kind,status_code,error_category,COUNT(*) FROM checks WHERE target_id=? AND checked_at>=? AND kind<>'ok' GROUP BY kind,status_code,error_category`,
		id, time.Now().Add(-retentionWindow).UnixMilli(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var status, count int
		var category sql.NullString
		if err = rows.Scan(&kind, &status, &category, &count); err != nil {
			return nil, err
		}
		out[normalizedErrorCategory(kind, status, category.String)] += count
	}
	return out, rows.Err()
}
