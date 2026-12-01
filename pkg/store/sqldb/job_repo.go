package sqldb

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/sandrpod/sandrpod/pkg/sandpod"
)

type jobRepo struct{ db *DB }

// NewJobRepo returns a SQLite-backed JobRepository.
func NewJobRepo(db *DB) *jobRepo {
	return &jobRepo{db: db}
}

func (r *jobRepo) AddJob(job *sandpod.Job) error {
	traceJSON, _ := json.Marshal(job.TraceContext)
	var resultJSON *string
	if job.Result != nil {
		b, _ := json.Marshal(job.Result)
		s := string(b)
		resultJSON = &s
	}
	_, err := r.db.Exec(`
		INSERT INTO jobs
		  (id, type, status, sandbox_name, routing_id, sandbox_id, region, provider_type,
		   poder_id, poder_url, vm_id, instance_type, image_id, command, language,
		   result, error_message, request, trace_context, owner, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		job.ID, string(job.Type), string(job.Status),
		job.SandboxName, job.RoutingID, job.SandboxID, job.Region, job.ProviderType,
		job.PoderID, job.PoderURL, job.VmID, job.InstanceType, job.ImageID,
		job.Command, job.Language,
		resultJSON, job.ErrorMessage, string(job.Request), string(traceJSON), job.Owner,
		job.CreatedAt.UTC().Format(time.RFC3339Nano),
		job.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("store/sqlite: job AddJob %q: %w", job.ID, err)
	}
	return nil
}

func (r *jobRepo) GetJob(id string) (*sandpod.Job, bool) {
	j, ok, err := r.getByID(id)
	if err != nil || !ok {
		return nil, false
	}
	return j, true
}

func (r *jobRepo) UpdateJob(id string, fn func(*sandpod.Job)) error {
	tx, err := r.db.Begin()
	if err != nil {
		return fmt.Errorf("store/sqlite: job UpdateJob begin: %w", err)
	}
	defer tx.Rollback()

	j, ok, err := r.getByIDTx(tx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("job %q not found", id)
	}

	fn(j)
	j.UpdatedAt = time.Now()

	if err := r.upsertTx(tx, j); err != nil {
		return err
	}
	return tx.Commit()
}

// PollJobs atomically resets timed-out IN_PROGRESS jobs to PENDING, then
// claims up to limit PENDING jobs (marks them IN_PROGRESS) and returns them.
//
// Concurrency: on SQLite the single writer (SetMaxOpenConns(1)) serialises this
// whole transaction; on Postgres the claim SELECT adds FOR UPDATE SKIP LOCKED
// (dialect ClaimLock) so concurrent pollers claim disjoint job sets.
func (r *jobRepo) PollJobs(jobTimeout time.Duration, limit int) ([]*sandpod.Job, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store/sqlite: PollJobs begin: %w", err)
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	cutoff := now.Add(-jobTimeout).Format(time.RFC3339Nano)
	nowStr := now.Format(time.RFC3339Nano)

	// Step 1: reset timed-out IN_PROGRESS jobs back to PENDING.
	// Use a Go-formatted timestamp for updated_at so the format is consistent
	// with the RFC3339Nano strings we compare in the WHERE clause.
	if _, err := tx.Exec(`
		UPDATE jobs SET status='PENDING', updated_at=?
		WHERE status='IN_PROGRESS' AND updated_at < ?`, nowStr, cutoff,
	); err != nil {
		return nil, fmt.Errorf("store/sqlite: PollJobs reset: %w", err)
	}

	// Step 2: select ids of PENDING jobs to claim. On Postgres the dialect adds
	// FOR UPDATE SKIP LOCKED so concurrent pollers claim disjoint sets; on SQLite
	// the single writer already serialises this (ClaimLock is empty).
	rows, err := tx.Query(
		`SELECT id FROM jobs WHERE status='PENDING' ORDER BY created_at LIMIT ?`+r.db.d.ClaimLock(), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store/sqlite: PollJobs select: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store/sqlite: PollJobs scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store/sqlite: PollJobs rows: %w", err)
	}
	rows.Close()

	if len(ids) == 0 {
		tx.Commit()
		return nil, nil
	}

	// Step 3: mark claimed jobs as IN_PROGRESS.
	for _, id := range ids {
		if _, err := tx.Exec(
			`UPDATE jobs SET status='IN_PROGRESS', updated_at=? WHERE id=?`, nowStr, id,
		); err != nil {
			return nil, fmt.Errorf("store/sqlite: PollJobs mark %q: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store/sqlite: PollJobs commit: %w", err)
	}

	// Step 4: read full rows outside the transaction (safe: single-writer connection).
	result := make([]*sandpod.Job, 0, len(ids))
	for _, id := range ids {
		j, ok, err := r.getByID(id)
		if err != nil || !ok {
			continue
		}
		result = append(result, j)
	}
	return result, nil
}

func (r *jobRepo) ListJobs() []*sandpod.Job {
	rows, err := r.db.Query(`SELECT ` + jobColumns + ` FROM jobs ORDER BY created_at`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanJobs(rows)
}

// ─── helpers ────────────────────────────────────────────────────────────────

// updated_at is read through ||” so the value arrives with the spelling it was
// stored with. The SQLite driver parses a DATETIME column into a Go time.Time
// before handing it to a string scan and re-renders it, which silently rewrites
// "…40.813130Z" to "…40.81313Z"; the optimistic claim compares the stored text, so
// a normalised copy is a value the row does not have. Postgres keeps TEXT as is and
// is unaffected by the concatenation.
const jobColumns = `id, type, status, sandbox_name, routing_id, sandbox_id, region, provider_type,
    poder_id, poder_url, vm_id, instance_type, image_id, command, language,
    result, error_message, request, trace_context, owner, created_at, updated_at||''`

func (r *jobRepo) getByID(id string) (*sandpod.Job, bool, error) {
	row := r.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, id)
	return scanJob(row)
}

func (r *jobRepo) getByIDTx(tx *Tx, id string) (*sandpod.Job, bool, error) {
	// RowLock (FOR UPDATE on PostgreSQL): UpdateJob reads, mutates and writes
	// the row back; without the lock two concurrent updates (a worker status
	// report and the resumer's claim, say) lose one of the two writes.
	row := tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`+r.db.d.RowLock(), id)
	return scanJob(row)
}

func (r *jobRepo) upsertTx(tx *Tx, j *sandpod.Job) error {
	traceJSON, _ := json.Marshal(j.TraceContext)
	var resultJSON *string
	if j.Result != nil {
		b, _ := json.Marshal(j.Result)
		s := string(b)
		resultJSON = &s
	}
	_, err := tx.Exec(`
		INSERT INTO jobs
		  (id, type, status, sandbox_name, routing_id, sandbox_id, region, provider_type,
		   poder_id, poder_url, vm_id, instance_type, image_id, command, language,
		   result, error_message, request, trace_context, owner, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
		  type=excluded.type, status=excluded.status,
		  sandbox_name=excluded.sandbox_name, routing_id=excluded.routing_id,
		  sandbox_id=excluded.sandbox_id,
		  region=excluded.region, provider_type=excluded.provider_type,
		  poder_id=excluded.poder_id, poder_url=excluded.poder_url,
		  vm_id=excluded.vm_id, instance_type=excluded.instance_type,
		  image_id=excluded.image_id, command=excluded.command,
		  language=excluded.language, result=excluded.result,
		  error_message=excluded.error_message, request=excluded.request,
		  trace_context=excluded.trace_context,
		  owner=excluded.owner, updated_at=excluded.updated_at`,
		j.ID, string(j.Type), string(j.Status),
		j.SandboxName, j.RoutingID, j.SandboxID, j.Region, j.ProviderType,
		j.PoderID, j.PoderURL, j.VmID, j.InstanceType, j.ImageID,
		j.Command, j.Language,
		resultJSON, j.ErrorMessage, string(j.Request), string(traceJSON), j.Owner,
		j.CreatedAt.UTC().Format(time.RFC3339Nano),
		j.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func scanJob(row *sql.Row) (*sandpod.Job, bool, error) {
	var (
		j          sandpod.Job
		jobType    string
		status     string
		resultJSON sql.NullString
		requestStr string
		traceJSON  string
		createdStr string
		updatedStr string
	)
	err := row.Scan(
		&j.ID, &jobType, &status,
		&j.SandboxName, &j.RoutingID, &j.SandboxID, &j.Region, &j.ProviderType,
		&j.PoderID, &j.PoderURL, &j.VmID, &j.InstanceType, &j.ImageID,
		&j.Command, &j.Language,
		&resultJSON, &j.ErrorMessage, &requestStr, &traceJSON,
		&j.Owner, &createdStr, &updatedStr,
	)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store/sqlite: job scan: %w", err)
	}
	j.Type = sandpod.JobType(jobType)
	j.Status = sandpod.JobStatus(status)
	if resultJSON.Valid {
		j.Result = &sandpod.JobResult{}
		json.Unmarshal([]byte(resultJSON.String), j.Result)
	}
	if requestStr != "" {
		j.Request = json.RawMessage(requestStr)
	}
	json.Unmarshal([]byte(traceJSON), &j.TraceContext)
	j.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	j.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	// Keep the spelling: an optimistic claim compares the stored text, and
	// re-formatting it can produce a different string for the same instant.
	j.UpdatedAtRaw = updatedStr
	return &j, true, nil
}

func scanJobs(rows *sql.Rows) []*sandpod.Job {
	var out []*sandpod.Job
	for rows.Next() {
		var (
			j          sandpod.Job
			jobType    string
			status     string
			resultJSON sql.NullString
			requestStr string
			traceJSON  string
			createdStr string
			updatedStr string
		)
		if err := rows.Scan(
			&j.ID, &jobType, &status,
			&j.SandboxName, &j.RoutingID, &j.SandboxID, &j.Region, &j.ProviderType,
			&j.PoderID, &j.PoderURL, &j.VmID, &j.InstanceType, &j.ImageID,
			&j.Command, &j.Language,
			&resultJSON, &j.ErrorMessage, &requestStr, &traceJSON,
			&j.Owner, &createdStr, &updatedStr,
		); err != nil {
			continue
		}
		j.Type = sandpod.JobType(jobType)
		j.Status = sandpod.JobStatus(status)
		if resultJSON.Valid {
			j.Result = &sandpod.JobResult{}
			json.Unmarshal([]byte(resultJSON.String), j.Result)
		}
		if requestStr != "" {
			j.Request = json.RawMessage(requestStr)
		}
		json.Unmarshal([]byte(traceJSON), &j.TraceContext)
		j.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		j.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
		// Same reason as scanJob: the resumer reads its rows through ListJobs,
		// and a claim compares this text with the stored one.
		j.UpdatedAtRaw = updatedStr
		out = append(out, &j)
	}
	return out
}

// ClaimJob moves updated_at only if nobody else did since the caller read it. One
// UPDATE, so the database does the arbitration — no locks held across a network
// round-trip to a worker.
// ClaimJobRaw is ClaimJob for rows whose timestamp may not be spelled the way Go
// spells it. The rows the outbox exists for are exactly the ones where that is
// possible — written by an earlier build, an import, or an operator's psql — and
// a claim that never matches there is a silent dead letter.
func (r *jobRepo) ClaimJobRaw(id, expectedRaw string, now time.Time) (bool, error) {
	res, err := r.db.Exec(
		`UPDATE jobs SET updated_at=? WHERE id=? AND updated_at=?`,
		now.UTC().Format(time.RFC3339Nano), id, expectedRaw)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (r *jobRepo) ClaimJob(id string, expected, now time.Time) (bool, error) {
	res, err := r.db.Exec(
		`UPDATE jobs SET updated_at=? WHERE id=? AND updated_at=?`,
		now.UTC().Format(time.RFC3339Nano), id, expected.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// PruneJobs removes terminal jobs older than before. Optional interface used by
// the server's background pruner.
func (r *jobRepo) PruneJobs(before time.Time) (int64, error) {
	res, err := r.db.Exec(`DELETE FROM jobs WHERE updated_at < ? AND status IN ('COMPLETED','FAILED')`,
		before.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, fmt.Errorf("store/sqldb: prune jobs: %w", err)
	}
	return res.RowsAffected()
}
