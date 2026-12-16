// Package store owns the schema and every rule that decides whether provider data is applied.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"runtime"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

var (
	ErrInvalid      = errors.New("invalid")
	ErrUnknownMatch = errors.New("unknown match")
)

var statuses = map[string]bool{
	"scheduled": true, "live": true, "innings_break": true, "completed": true, "abandoned": true,
}

type Store struct {
	w *sql.DB // single connection; every transaction starts with BEGIN IMMEDIATE
	r *sql.DB // query_only readers, never blocked by the writer under WAL
}

// Open creates or opens the database at path and applies the schema and seed.
func Open(path string) (*Store, error) {
	const common = "?_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"
	w, err := sql.Open("sqlite", path+common+"&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	if _, err := w.Exec(schema); err != nil {
		w.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	r, err := sql.Open("sqlite", path+common+"&_pragma=query_only(1)")
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(runtime.NumCPU())
	return &Store{w: w, r: r}, nil
}

func (s *Store) Close() error {
	return errors.Join(s.r.Close(), s.w.Close())
}

// Snapshot uses pointers for required numbers so a missing field is not read as 0.
type Snapshot struct {
	Sequence *int64 `json:"sequence"`
	Revision *int64 `json:"revision"`
	Status   string `json:"status"`
	Innings  *int64 `json:"innings"`
	Runs     *int64 `json:"runs"`
	Wickets  *int64 `json:"wickets"`
	Overs    string `json:"overs"`
	AsOf     string `json:"asOf"`
}

func (s *Snapshot) validate() error {
	switch {
	case s.Sequence == nil || *s.Sequence < 0:
		return invalid("snapshot.sequence must be a non-negative integer")
	case s.Revision == nil || *s.Revision < 1:
		return invalid("snapshot.revision must be an integer of at least 1")
	case !statuses[s.Status]:
		return invalid(fmt.Sprintf("snapshot.status %q is not a known status", s.Status))
	case s.Innings == nil || *s.Innings < 1:
		return invalid("snapshot.innings must be an integer of at least 1")
	case s.Runs == nil || *s.Runs < 0:
		return invalid("snapshot.runs must be a non-negative integer")
	case s.Wickets == nil || *s.Wickets < 0:
		return invalid("snapshot.wickets must be a non-negative integer")
	case s.Overs == "":
		return invalid("snapshot.overs is required")
	}
	return nil
}

func invalid(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

// PushResult reports what one webhook delivery changed.
type PushResult struct {
	DeliveryID        string `json:"deliveryId"`
	Duplicate         bool   `json:"duplicate"`
	SnapshotApplied   bool   `json:"snapshotApplied"`
	CommentaryApplied bool   `json:"commentaryApplied"`
}

// ApplyPush records the delivery and its parts in one transaction; a repeated delivery id changes nothing.
func (s *Store) ApplyPush(ctx context.Context, provider, deliveryID, providerMatchID string, snap *Snapshot) (PushResult, error) {
	res := PushResult{DeliveryID: deliveryID}
	if snap != nil {
		if err := snap.validate(); err != nil {
			return res, err
		}
	}
	matchID, err := s.matchID(ctx, provider, providerMatchID)
	if err != nil {
		return res, err
	}
	now := timestamp()
	err = s.write(ctx, func(tx *sql.Tx) error {
		n, err := execN(ctx, tx, `INSERT INTO deliveries (provider, delivery_id, received_at)
			VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, provider, deliveryID, now)
		if err != nil {
			return err
		}
		if n == 0 {
			res.Duplicate = true
			return nil
		}
		if snap != nil {
			res.SnapshotApplied, err = upsertSnapshot(ctx, tx, matchID, provider, snap, now)
		}
		return err
	})
	return res, err
}

// The newer-tuple check and the write are one statement, so concurrent writers cannot regress it.
func upsertSnapshot(ctx context.Context, tx *sql.Tx, matchID, provider string, snap *Snapshot, now string) (bool, error) {
	n, err := execN(ctx, tx, `
		INSERT INTO snapshots (match_id, provider, seq, rev, status, innings, runs, wickets, overs, source_time, received_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (match_id, provider) DO UPDATE SET
			seq = excluded.seq, rev = excluded.rev, status = excluded.status,
			innings = excluded.innings, runs = excluded.runs, wickets = excluded.wickets,
			overs = excluded.overs, source_time = excluded.source_time, received_at = excluded.received_at
		WHERE (excluded.seq, excluded.rev) > (snapshots.seq, snapshots.rev)`,
		matchID, provider, *snap.Sequence, *snap.Revision, snap.Status,
		*snap.Innings, *snap.Runs, *snap.Wickets, snap.Overs, nullIfEmpty(snap.AsOf), now)
	return n == 1, err
}

// Score fields stay null until the serving provider has sent a snapshot.
type Score struct {
	MatchID    string  `json:"matchId"`
	Source     *string `json:"source"`
	Status     string  `json:"status"`
	Innings    *int64  `json:"innings"`
	Runs       *int64  `json:"runs"`
	Wickets    *int64  `json:"wickets"`
	Overs      *string `json:"overs"`
	AsOf       *string `json:"asOf"`
	ReceivedAt *string `json:"receivedAt"`
}

func (s *Store) Score(ctx context.Context, matchID, primary string) (Score, error) {
	sc := Score{MatchID: matchID, Status: "scheduled"}
	err := s.read(ctx, func(tx *sql.Tx) error {
		source, err := pickSource(ctx, tx, matchID, primary)
		if err != nil || source == nil {
			return err
		}
		sc.Source = source
		err = tx.QueryRowContext(ctx, `
			SELECT status, innings, runs, wickets, overs, source_time, received_at
			FROM snapshots WHERE match_id = ? AND provider = ?`, matchID, *source).
			Scan(&sc.Status, &sc.Innings, &sc.Runs, &sc.Wickets, &sc.Overs, &sc.AsOf, &sc.ReceivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return sc, err
}

// pickSource returns the primary if it has any data for the match, else another provider, else nil.
func pickSource(ctx context.Context, tx *sql.Tx, matchID, primary string) (*string, error) {
	var known bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM match_map WHERE match_id = ?)`, matchID).Scan(&known); err != nil {
		return nil, err
	}
	if !known {
		return nil, fmt.Errorf("%w: %q", ErrUnknownMatch, matchID)
	}
	var p string
	err := tx.QueryRowContext(ctx, `
		SELECT provider FROM (
			SELECT provider FROM snapshots WHERE match_id = ?
			UNION
			SELECT provider FROM commentary WHERE match_id = ?)
		ORDER BY provider = ? DESC, provider
		LIMIT 1`, matchID, matchID, primary).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) matchID(ctx context.Context, provider, providerMatchID string) (string, error) {
	var id string
	err := s.r.QueryRowContext(ctx, `SELECT match_id FROM match_map WHERE provider = ? AND provider_match_id = ?`,
		provider, providerMatchID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %s %q", ErrUnknownMatch, provider, providerMatchID)
	}
	return id, err
}

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// read runs fn in one read transaction so all its queries see the same state.
func (s *Store) read(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func execN(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	r, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

func timestamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
