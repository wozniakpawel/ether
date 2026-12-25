package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer reads each library view through one policy. Viewers whose rules
// compile to the same program share the policy, and with it the cells.
type shelfViewerRef struct {
	view, library core.LibraryID
	policy        int64
}

func shelfViewerRefs(ctx context.Context, q queryer, viewer int64) ([]shelfViewerRef, error) {
	rows, err := q.QueryContext(ctx, "SELECT view_id,library_id,policy_id FROM plugin_shelf_viewer WHERE viewer_id=? ORDER BY view_id", viewer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []shelfViewerRef
	for rows.Next() {
		var ref shelfViewerRef
		if err := rows.Scan(&ref.view, &ref.library, &ref.policy); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// PublishShelfAdmission records the policy a viewer reads a library view
// through. It writes a handful of small rows and no item rows: online work
// indexes the items, and Browse uses the exact predicate until it has.
//
// A policy that is new to the library starts from the cells of the policy
// the viewer read before. A rule change then rewrites only the items the
// two policies disagree about, and a program that merely compiles to
// different text after an upgrade rewrites none.
func (s *Service) PublishShelfAdmission(ctx context.Context, viewer int64, lib, view core.LibraryID, rank TitleRankPolicy) error {
	rank.TitleGenresIndexed, rank.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, rank.Decl.Key)
	if viewer <= 0 {
		return nil
	}
	d := store.DialectOf(s.db)
	program := shelfStaticProgram(d, rank)
	plan, err := shelfExpectedPlan(ctx, s.db, d, lib, rank.Decl)
	if err != nil {
		return err
	}
	planHash := plan.hash()
	// Nearly every publication changes nothing: the viewer already reads
	// this program and the library already has this plan.
	var behind bool
	err = s.db.QueryRowContext(ctx, `SELECT l.built<l.epoch FROM plugin_shelf_viewer v
		JOIN plugin_shelf_policy p ON p.library_id=v.library_id AND p.policy_id=v.policy_id
		JOIN plugin_shelf_library l ON l.library_id=v.library_id
		WHERE v.viewer_id=? AND v.view_id=? AND v.library_id=? AND p.program_hash=? AND l.plan_hash=?`,
		viewer, view, lib, program.hash, planHash).Scan(&behind)
	if err == nil {
		if behind {
			s.submitShelfWork(lib)
		}
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockPluginShelfViewers(ctx, tx, d, viewer); err != nil {
		return err
	}
	var known bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM auth_users WHERE id=?)", viewer).Scan(&known); err != nil || !known {
		return err
	}
	var previous shelfViewerRef
	err = tx.QueryRowContext(ctx, "SELECT library_id,policy_id FROM plugin_shelf_viewer WHERE viewer_id=? AND view_id=?",
		viewer, view).Scan(&previous.library, &previous.policy)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	libraries := []core.LibraryID{lib}
	if previous.policy != 0 {
		libraries = append(libraries, previous.library)
	}
	if err := lockShelfLibraries(ctx, tx, d, libraries); err != nil {
		return err
	}
	var installed bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_kinds WHERE library_id=?)", lib).Scan(&installed); err != nil || !installed {
		return err
	}
	st, err := loadShelfState(ctx, tx, lib)
	if err != nil {
		return err
	}
	switch {
	case st == nil:
		for i := range plan.Lists {
			plan.Lists[i].Since = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_library
			(library_id,epoch,built,pass,pass_seq,plan_hash,plan,plan_since,next_policy,next_cell) VALUES(?,1,0,0,0,?,?,1,1,1)`,
			lib, planHash, plan.encode()); err != nil {
			return err
		}
		// The first pass has not begun, so it serves everything added here.
		st = &shelfState{library: lib, epoch: 1, planHash: planHash, plan: plan, planSince: 1, nextPolicy: 1, nextCell: 1, moved: true}
	case st.planHash != planHash && plan.Format >= st.plan.Format:
		st.replan(plan, planHash)
	}

	var policy int64
	err = tx.QueryRowContext(ctx, "SELECT policy_id FROM plugin_shelf_policy WHERE library_id=? AND program_hash=?",
		lib, program.hash).Scan(&policy)
	if err == sql.ErrNoRows {
		policy = st.nextPolicy
		st.nextPolicy++
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_policy
			(library_id,policy_id,collection_id,program_hash,predicate,arguments,since) VALUES(?,?,?,?,?,?,?)`,
			lib, policy, program.collection, program.hash, program.where, program.encoded, st.next()); err != nil {
			return err
		}
		if previous.policy != 0 && previous.library == lib {
			// Readers ignore these rows until a pass has checked every item
			// against the new program.
			if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_cell(library_id,policy_id,band,cell_id,level)
				SELECT c.library_id,?,c.band,c.cell_id,c.level FROM plugin_shelf_cell c
				JOIN plugin_shelf_policy p ON p.library_id=c.library_id AND p.policy_id=c.policy_id
				WHERE c.library_id=? AND c.policy_id=? AND p.collection_id=?`,
				policy, lib, previous.policy, program.collection); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_viewer(viewer_id,view_id,library_id,policy_id) VALUES(?,?,?,?)
		ON CONFLICT(viewer_id,view_id) DO UPDATE SET library_id=excluded.library_id,policy_id=excluded.policy_id`,
		viewer, view, lib, policy); err != nil {
		return err
	}
	var work []core.LibraryID
	if previous.policy != 0 && (previous.library != lib || previous.policy != policy) {
		orphans, err := releaseShelfPolicy(ctx, tx, previous.library, previous.policy)
		if err != nil {
			return err
		}
		switch {
		case !orphans:
		case previous.library == lib:
			st.next()
		default:
			if err := advanceShelfEpoch(ctx, tx, previous.library); err != nil {
				return err
			}
			work = append(work, previous.library)
		}
	}
	if st.moved {
		if _, err := tx.ExecContext(ctx, "UPDATE plugin_shelf_library SET epoch=?,plan_hash=?,plan=?,plan_since=?,next_policy=? WHERE library_id=?",
			st.epoch, st.planHash, st.plan.encode(), st.planSince, st.nextPolicy, lib); err != nil {
			return err
		}
	}
	if st.built < st.epoch {
		work = append(work, lib)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.submitShelfWork(work...)
	return nil
}

// replan gives the library a new plan. A list the old plan already had keeps
// its place, so a change to one shelf never takes the others out of service.
func (st *shelfState) replan(plan shelfPlan, hash string) {
	epoch := st.next()
	frame := func(p shelfPlan) string {
		raw, _ := json.Marshal(shelfPlan{Format: p.Format, Root: p.Root, Levels: p.Levels})
		return string(raw)
	}
	same := frame(plan) == frame(st.plan)
	if !same {
		st.planSince = epoch
	}
	for i := range plan.Lists {
		plan.Lists[i].Since = epoch
		if plan.Format != st.plan.Format {
			continue
		}
		for _, old := range st.plan.Lists {
			if shelfListSame(old, plan.Lists[i]) {
				plan.Lists[i].Since = old.Since
				break
			}
		}
	}
	st.plan, st.planHash = plan, hash
}

func shelfListSame(a, b shelfList) bool {
	a.Since, b.Since = 0, 0
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

// releaseShelfPolicy removes a policy no viewer reads through any more.
// Cells keep their other policies. It reports whether a cell was left with
// none: nothing reads that cell's rows, and the next pass removes them.
func releaseShelfPolicy(ctx context.Context, tx *sql.Tx, library core.LibraryID, policy int64) (bool, error) {
	var referenced bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_shelf_viewer WHERE library_id=? AND policy_id=?)",
		library, policy).Scan(&referenced); err != nil || referenced {
		return false, err
	}
	var orphans bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_shelf_cell c WHERE c.library_id=? AND c.policy_id=?
		AND NOT EXISTS (SELECT 1 FROM plugin_shelf_cell o
			WHERE o.library_id=c.library_id AND o.cell_id=c.cell_id AND o.policy_id<>c.policy_id))`,
		library, policy).Scan(&orphans); err != nil {
		return false, err
	}
	for _, table := range []string{"plugin_shelf_policy", "plugin_shelf_cell"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE library_id=? AND policy_id=?", library, policy); err != nil {
			return false, err
		}
	}
	return orphans, nil
}

func advanceShelfEpoch(ctx context.Context, tx *sql.Tx, library core.LibraryID) error {
	_, err := tx.ExecContext(ctx, "UPDATE plugin_shelf_library SET epoch=epoch+1 WHERE library_id=?", library)
	return err
}

// removeShelfViewerRefs drops the viewer's references that keep rejects,
// and the policies that leaves unread. It returns the libraries in which a
// pass is now due.
func removeShelfViewerRefs(ctx context.Context, tx *sql.Tx, d store.Dialect, viewer int64, keep func(core.LibraryID) bool) ([]core.LibraryID, error) {
	refs, err := shelfViewerRefs(ctx, tx, viewer)
	if err != nil {
		return nil, err
	}
	refs = slices.DeleteFunc(refs, func(ref shelfViewerRef) bool { return keep != nil && keep(ref.view) })
	if len(refs) == 0 {
		return nil, nil
	}
	libraries := make([]core.LibraryID, len(refs))
	for i, ref := range refs {
		libraries[i] = ref.library
	}
	if err := lockShelfLibraries(ctx, tx, d, libraries); err != nil {
		return nil, err
	}
	var due []core.LibraryID
	for _, ref := range refs {
		if _, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_viewer WHERE viewer_id=? AND view_id=?", viewer, ref.view); err != nil {
			return nil, err
		}
		orphans, err := releaseShelfPolicy(ctx, tx, ref.library, ref.policy)
		if err != nil {
			return nil, err
		}
		if orphans && !slices.Contains(due, ref.library) {
			if err := advanceShelfEpoch(ctx, tx, ref.library); err != nil {
				return nil, err
			}
			due = append(due, ref.library)
		}
	}
	return due, nil
}

func (s *Service) dropShelfViewerRefs(ctx context.Context, viewer int64, keep func(core.LibraryID) bool) error {
	refs, err := shelfViewerRefs(ctx, s.db, viewer)
	if err != nil || !slices.ContainsFunc(refs, func(ref shelfViewerRef) bool { return keep == nil || !keep(ref.view) }) {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d := store.DialectOf(s.db)
	if err := store.LockPluginShelfViewers(ctx, tx, d, viewer); err != nil {
		return err
	}
	due, err := removeShelfViewerRefs(ctx, tx, d, viewer, keep)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.submitShelfWork(due...)
	return nil
}

// RemoveShelfAdmissionViewer drops every reference of a viewer that no
// longer exists.
func (s *Service) RemoveShelfAdmissionViewer(ctx context.Context, viewer int64) error {
	return s.dropShelfViewerRefs(ctx, viewer, nil)
}

// PruneViewerShelfLibraries drops a viewer's references to views that are
// no longer granted.
func (s *Service) PruneViewerShelfLibraries(ctx context.Context, viewer int64, allowed []core.LibraryID) error {
	return s.dropShelfViewerRefs(ctx, viewer, func(view core.LibraryID) bool { return slices.Contains(allowed, view) })
}

// A durable account purge removes the viewer's references in the account
// deletion transaction. A pass it makes due is submitted by the library's
// next reader or publication.
func purgeShelfAdmissionViewer(ctx context.Context, tx *sql.Tx, viewerID int64) error {
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return err
	}
	_, err = removeShelfViewerRefs(ctx, tx, d, viewerID, nil)
	return err
}

// The surviving account keeps its own references. They are republished with
// its merged policy.
func mergeShelfAdmissionViewer(ctx context.Context, tx *sql.Tx, from, into int64) error {
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return err
	}
	_, err = removeShelfViewerRefs(ctx, tx, d, from, nil)
	return err
}

// HasShelfAdmissionWhere reports whether a viewer satisfying the
// caller-supplied join and predicate has published libraryID's own view.
func (s *Service) HasShelfAdmissionWhere(ctx context.Context, libraryID core.LibraryID, viewerJoin, viewerPredicate string) (bool, error) {
	var published bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_shelf_viewer v "+
		viewerJoin+" WHERE v.library_id=? AND v.view_id=v.library_id AND "+viewerPredicate+")", libraryID).Scan(&published)
	return published, err
}

// purgeShelfLibrary removes everything the index holds for a library that
// is being deleted, in the transaction that deletes its items.
func purgeShelfLibrary(ctx context.Context, tx *sql.Tx, library core.LibraryID) error {
	for _, table := range append(slices.Clone(shelfTables), "plugin_shelf_admission_dirty") {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE library_id=?", library); err != nil {
			return err
		}
	}
	return nil
}
