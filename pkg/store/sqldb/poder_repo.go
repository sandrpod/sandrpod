package sqldb

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/sandrpod/sandrpod/pkg/sandpod"
)

type poderRepo struct{ db *DB }

// NewPoderRepo returns a SQLite-backed PoderRepository.
func NewPoderRepo(db *DB) *poderRepo {
	return &poderRepo{db: db}
}

func (r *poderRepo) Register(req *sandpod.RegisterPoderRequest) (*sandpod.PoderInfo, error) {
	now := time.Now().UTC()

	// Upsert: update resources on re-register, preserve created_at if already exists.
	_, err := r.db.Exec(`
		INSERT INTO poders
		  (id, name, url, region, provider_type, vm_id, state,
		   cpu_cores, memory_bytes, max_containers, arch, os, os_version, kernel_version,
		   capabilities, workspace, usage_containers, usage_cpu, usage_memory,
		   last_heartbeat, created_at)
		VALUES (?,?,?,?,?,?,'ONLINE',?,?,?,?,?,?,?,?,?,0,0,0,?,?)
		ON CONFLICT(id) DO UPDATE SET
		  name=excluded.name, url=excluded.url, region=excluded.region,
		  provider_type=excluded.provider_type, vm_id=excluded.vm_id, state='ONLINE',
		  cpu_cores=excluded.cpu_cores, memory_bytes=excluded.memory_bytes,
		  max_containers=excluded.max_containers, arch=excluded.arch,
		  os=excluded.os, os_version=excluded.os_version,
		  kernel_version=excluded.kernel_version,
		  capabilities=excluded.capabilities,
		  -- A reconnect may arrive without a tenant (a worker on a provisioned VM
		  -- dials in with the platform token; the tenant comes from a record that is
		  -- consumed once). Overwriting a scoped record with an empty value makes a
		  -- worker disappear from the workspace that owns it, so an empty value
		  -- never clears one.
		  workspace=CASE WHEN excluded.workspace='' THEN poders.workspace ELSE excluded.workspace END,
		  last_heartbeat=excluded.last_heartbeat`,
		req.ID, req.Name, req.URL, req.Region, req.ProviderType, req.VMID,
		req.Resources.CPUCores, req.Resources.MemoryBytes, req.Resources.MaxContainers,
		req.Resources.Arch, req.Resources.OS, req.Resources.OSVersion, req.Resources.KernelVersion,
		strings.Join(req.Capabilities, ","), req.Workspace,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, fmt.Errorf("store/sqlite: poder Register %q: %w", req.ID, err)
	}

	p, ok, err := r.getByID(req.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("store/sqlite: poder %q not found after register", req.ID)
	}
	return p, nil
}

func (r *poderRepo) Heartbeat(id string, usage *sandpod.HeartbeatRequest) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// A heartbeat is proof the worker is alive, so it also clears OFFLINE: a
	// node that missed the offline window and then came back otherwise stayed
	// OFFLINE for good, because every later heartbeat left the state alone.
	res, err := r.db.Exec(`
		UPDATE poders SET
		  usage_containers=?, usage_cpu=?, usage_memory=?,
		  state='ONLINE',
		  last_heartbeat=?
		WHERE id=?`,
		usage.Containers, usage.CPUUsage, usage.MemoryUsage, now, id,
	)
	if err != nil {
		return fmt.Errorf("store/sqlite: poder Heartbeat %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("poder %q not found", id)
	}
	return nil
}

func (r *poderRepo) Get(id string) (*sandpod.PoderInfo, bool) {
	p, ok, err := r.getByID(id)
	if err != nil || !ok {
		return nil, false
	}
	return p, true
}

func (r *poderRepo) List() []*sandpod.PoderInfo {
	rows, err := r.db.Query(`SELECT ` + poderColumns + ` FROM poders ORDER BY created_at`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanPoders(rows)
}

// SelectBest returns the least-loaded ONLINE Poder matching the filters.
// The scoring formula mirrors the in-memory implementation:
//
//	score = (containers/max_containers)*0.6 + cpu*0.2 + memory*0.2
func (r *poderRepo) SelectBest(region, providerType string) (*sandpod.PoderInfo, error) {
	return r.SelectBestFor(region, providerType, nil, "")
}

// SelectBestFor is SelectBest plus a capability requirement. The capability
// column is a comma-separated list, so the filter is a LIKE on delimiters
// rather than a join: '%,egress,%' against ','||capabilities||','.
//
// LIKE rather than instr(): instr() is SQLite-only, and using it made worker
// selection fail outright on PostgreSQL ("function instr(text, text) does not
// exist"), which reads in the log as "no worker registered" — the sandbox
// simply never got placed. The PG test suite catches it now (TestPostgres_Repos).
func (r *poderRepo) SelectBestFor(region, providerType string, require []string, tenant string) (*sandpod.PoderInfo, error) {
	var q strings.Builder
	q.WriteString(`
		SELECT id FROM poders
		WHERE state='ONLINE'
		  AND usage_containers < max_containers
		  AND (? = '' OR region = ?)
		  AND (? = '' OR provider_type = ?)`)
	args := []any{region, region, providerType, providerType}
	// One condition per required capability, not just the first. A sandbox that
	// asks for egress AND gVisor (or egress AND a GPU) must land on a worker
	// with both; filtering on require[0] alone placed it on a worker holding one
	// of the two, which then ran without the wall or without the GPU.
	for _, capability := range require {
		q.WriteString(` AND (',' || capabilities || ',') LIKE '%,' || ? || ',%'`)
		args = append(args, capability)
	}
	q.WriteString(`
		  AND (? = '' OR workspace = '' OR workspace = ?)
		ORDER BY
		  (CAST(usage_containers AS REAL) / NULLIF(max_containers, 0)) * 0.6
		  + usage_cpu    * 0.2
		  + usage_memory * 0.2 ASC
		LIMIT 1`)
	args = append(args, tenant, tenant)

	var id string
	err := r.db.QueryRow(q.String(), args...).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("no available poder found (region=%q provider=%q)", region, providerType)
	}
	if err != nil {
		return nil, fmt.Errorf("store/sqlite: poder SelectBest: %w", err)
	}

	p, ok, err := r.getByID(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("store/sqlite: poder %q disappeared after SelectBest", id)
	}
	return p, nil
}

func (r *poderRepo) UpdateUsage(id string, fn func(*sandpod.PoderUsage)) error {
	tx, err := r.db.Begin()
	if err != nil {
		return fmt.Errorf("store/sqlite: poder UpdateUsage begin: %w", err)
	}
	defer tx.Rollback()

	p, ok, err := r.getByIDTx(tx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("poder %q not found", id)
	}

	fn(&p.Usage)

	_, err = tx.Exec(`
		UPDATE poders SET usage_containers=?, usage_cpu=?, usage_memory=? WHERE id=?`,
		p.Usage.Containers, p.Usage.CPUUsage, p.Usage.MemoryUsage, id,
	)
	if err != nil {
		return fmt.Errorf("store/sqlite: poder UpdateUsage exec: %w", err)
	}
	return tx.Commit()
}

func (r *poderRepo) SetOffline(id string) {
	r.db.Exec(`UPDATE poders SET state='OFFLINE' WHERE id=?`, id)
}

func (r *poderRepo) SetOnline(id string) error {
	// Refreshing last_heartbeat matters in multi-instance mode: another node's
	// liveness sweep only sees the column, and leaving it at the pre-offline
	// value marked the worker OFFLINE again on its next pass.
	res, err := r.db.Exec(`UPDATE poders SET state='ONLINE', last_heartbeat=? WHERE id=?`,
		time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return fmt.Errorf("set poder online: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("poder %s not found", id)
	}
	return nil
}

func (r *poderRepo) Delete(id string) error {
	res, err := r.db.Exec(`DELETE FROM poders WHERE id=?`, id)
	if err != nil {
		return fmt.Errorf("delete poder: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("poder %s not found", id)
	}
	return nil
}

// ─── helpers ────────────────────────────────────────────────────────────────

const poderColumns = `id, name, url, region, provider_type, vm_id, state,
    cpu_cores, memory_bytes, max_containers, arch, os, os_version, kernel_version,
    capabilities, workspace, usage_containers, usage_cpu, usage_memory,
    last_heartbeat, created_at`

func (r *poderRepo) getByID(id string) (*sandpod.PoderInfo, bool, error) {
	row := r.db.QueryRow(`SELECT `+poderColumns+` FROM poders WHERE id=?`, id)
	return scanPoder(row)
}

func (r *poderRepo) getByIDTx(tx *Tx, id string) (*sandpod.PoderInfo, bool, error) {
	// RowLock (FOR UPDATE on PostgreSQL): the caller modifies the row and writes
	// it back, so a concurrent transaction must wait rather than decide from the
	// same snapshot and overwrite the other's change.
	row := tx.QueryRow(`SELECT `+poderColumns+` FROM poders WHERE id=?`+r.db.d.RowLock(), id)
	return scanPoder(row)
}

func scanPoder(row *sql.Row) (*sandpod.PoderInfo, bool, error) {
	var (
		p            sandpod.PoderInfo
		state        string
		caps         string
		heartbeatStr string
		createdStr   string
	)
	err := row.Scan(
		&p.ID, &p.Name, &p.URL, &p.Region, &p.ProviderType, &p.VMID, &state,
		&p.Resources.CPUCores, &p.Resources.MemoryBytes, &p.Resources.MaxContainers,
		&p.Resources.Arch, &p.Resources.OS, &p.Resources.OSVersion, &p.Resources.KernelVersion,
		&caps, &p.Workspace,
		&p.Usage.Containers, &p.Usage.CPUUsage, &p.Usage.MemoryUsage,
		&heartbeatStr, &createdStr,
	)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store/sqlite: poder scan: %w", err)
	}
	p.Capabilities = splitCapabilities(caps)
	p.State = sandpod.PoderState(state)
	p.LastHeartbeat, _ = time.Parse(time.RFC3339Nano, heartbeatStr)
	p.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	return &p, true, nil
}

func scanPoders(rows *sql.Rows) []*sandpod.PoderInfo {
	var out []*sandpod.PoderInfo
	for rows.Next() {
		var (
			p            sandpod.PoderInfo
			state        string
			caps         string
			heartbeatStr string
			createdStr   string
		)
		if err := rows.Scan(
			&p.ID, &p.Name, &p.URL, &p.Region, &p.ProviderType, &p.VMID, &state,
			&p.Resources.CPUCores, &p.Resources.MemoryBytes, &p.Resources.MaxContainers,
			&p.Resources.Arch, &p.Resources.OS, &p.Resources.OSVersion, &p.Resources.KernelVersion,
			&caps, &p.Workspace,
			&p.Usage.Containers, &p.Usage.CPUUsage, &p.Usage.MemoryUsage,
			&heartbeatStr, &createdStr,
		); err != nil {
			continue
		}
		p.Capabilities = splitCapabilities(caps)
		p.State = sandpod.PoderState(state)
		p.LastHeartbeat, _ = time.Parse(time.RFC3339Nano, heartbeatStr)
		p.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, &p)
	}
	return out
}

// splitCapabilities parses the comma-separated column back into a list.
func splitCapabilities(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if c := strings.TrimSpace(part); c != "" {
			out = append(out, c)
		}
	}
	return out
}
