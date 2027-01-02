package store

import (
	"context"
	"strings"

	"github.com/cooperspencer/frg/internal/protect"
)

// Protections returns a repository's branch protection rules.
func (s *Store) Protections(ctx context.Context, repoID int64) ([]protect.Rule, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT pattern, push, allow_force, allow_delete, approvals, checks, block_changes, admin_bypass, require_signed, merge_result,
		max_critical_vulns, max_high_vulns, block_on_secrets, block_on_test_failures, max_coverage_drop, min_coverage, block_threads
		FROM branch_protections WHERE repo_id=? ORDER BY pattern`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protect.Rule
	for rows.Next() {
		var r protect.Rule
		var checks string
		var maxCrit, maxHigh int
		var maxDrop, minCov float64
		if err := rows.Scan(&r.Pattern, &r.Push, &r.AllowForce, &r.AllowDelete, &r.Approvals, &checks, &r.BlockOnChanges, &r.AdminBypass, &r.RequireSigned, &r.MergeResult,
			&maxCrit, &maxHigh, &r.BlockOnSecrets, &r.BlockOnTestFailures, &maxDrop, &minCov, &r.BlockOnThreads); err != nil {
			return nil, err
		}
		if checks != "" {
			r.Checks = strings.Split(checks, ",")
		}
		if maxCrit >= 0 {
			v := maxCrit
			r.MaxCriticalVulns = &v
		}
		if maxHigh >= 0 {
			v := maxHigh
			r.MaxHighVulns = &v
		}
		if maxDrop >= 0 {
			v := maxDrop
			r.MaxCoverageDrop = &v
		}
		if minCov >= 0 {
			v := minCov
			r.MinCoverage = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveProtection creates or replaces the rule for r.Pattern.
func (s *Store) SaveProtection(ctx context.Context, repoID int64, r protect.Rule) error {
	maxCrit, maxHigh := -1, -1
	maxDrop, minCov := -1.0, -1.0
	if r.MaxCriticalVulns != nil {
		maxCrit = *r.MaxCriticalVulns
	}
	if r.MaxHighVulns != nil {
		maxHigh = *r.MaxHighVulns
	}
	if r.MaxCoverageDrop != nil {
		maxDrop = *r.MaxCoverageDrop
	}
	if r.MinCoverage != nil {
		minCov = *r.MinCoverage
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO branch_protections(repo_id,pattern,push,allow_force,allow_delete,approvals,checks,block_changes,admin_bypass,require_signed,merge_result,
		max_critical_vulns,max_high_vulns,block_on_secrets,block_on_test_failures,max_coverage_drop,min_coverage,block_threads,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(repo_id,pattern) DO UPDATE SET push=excluded.push, allow_force=excluded.allow_force, allow_delete=excluded.allow_delete,
			approvals=excluded.approvals, checks=excluded.checks, block_changes=excluded.block_changes, admin_bypass=excluded.admin_bypass,
			require_signed=excluded.require_signed, merge_result=excluded.merge_result,
			max_critical_vulns=excluded.max_critical_vulns, max_high_vulns=excluded.max_high_vulns,
			block_on_secrets=excluded.block_on_secrets, block_on_test_failures=excluded.block_on_test_failures,
			max_coverage_drop=excluded.max_coverage_drop, min_coverage=excluded.min_coverage, block_threads=excluded.block_threads`,
		repoID, r.Pattern, r.Push, b2i(r.AllowForce), b2i(r.AllowDelete), r.Approvals, strings.Join(r.Checks, ","), b2i(r.BlockOnChanges), b2i(r.AdminBypass), b2i(r.RequireSigned), b2i(r.MergeResult),
		maxCrit, maxHigh, b2i(r.BlockOnSecrets), b2i(r.BlockOnTestFailures), maxDrop, minCov, b2i(r.BlockOnThreads), now())
	return err
}

func (s *Store) DeleteProtection(ctx context.Context, repoID int64, pattern string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM branch_protections WHERE repo_id=? AND pattern=?`, repoID, pattern)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
