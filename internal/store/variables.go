package store

import (
	"context"
	"time"
)

// Variable is a plaintext CI variable: of a repository, of a user or
// organization whose repositories inherit it, or of a deployment environment.
type Variable struct {
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// VariableScope selects the variables of a repository or of an owner. Exactly
// one is set.
type VariableScope struct {
	RepoID  int64
	OwnerID int64
}

func (sc VariableScope) sql() (table, col string, id int64) {
	if sc.RepoID != 0 {
		return "repo_variables", "repo_id", sc.RepoID
	}
	return "owner_variables", "owner_id", sc.OwnerID
}

// Variables lists the variables of one scope, sorted by name.
func (s *Store) Variables(ctx context.Context, sc VariableScope) ([]Variable, error) {
	table, col, id := sc.sql()
	return s.variables(ctx, table, col, id)
}

func (s *Store) variables(ctx context.Context, table, col string, id int64) ([]Variable, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT name, value, created_at, updated_at FROM `+table+` WHERE `+col+`=? ORDER BY name`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Variable{}
	for rows.Next() {
		var v Variable
		var c, u int64
		if err := rows.Scan(&v.Name, &v.Value, &c, &u); err != nil {
			return nil, err
		}
		v.CreatedAt, v.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetVariable creates or changes a variable. It reports false, and does
// nothing, if the variable is new and the scope has limit variables already.
func (s *Store) SetVariable(ctx context.Context, sc VariableScope, name, value string, limit int) (bool, error) {
	table, col, id := sc.sql()
	res, err := s.db.ExecContext(ctx, `INSERT INTO `+table+`(`+col+`,name,value,created_at,updated_at)
		SELECT ?1,?2,?3,?4,?4 WHERE EXISTS (SELECT 1 FROM `+table+` WHERE `+col+`=?1 AND name=?2)
			OR (SELECT COUNT(*) FROM `+table+` WHERE `+col+`=?1) < ?5
		ON CONFLICT(`+col+`,name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		id, name, value, now(), limit)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) DeleteVariable(ctx context.Context, sc VariableScope, name string) error {
	table, col, id := sc.sql()
	res, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+col+`=? AND name=?`, id, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
