package imports

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"

	"github.com/useopendesk/opendesk/internal/helpdesk/imports/source"
)

// An import's first run on a self-hosted instance may keep a local copy of what it read
// from the source, under DATA_DIR/imports/<import id>, so a resumed run doesn't ask the
// source again (source.Options.Copy). The copy goes when the import completes, is canceled
// or undone, and the sweep removes any copy whose import can no longer resume. It is only
// a saving: an import goes on without one.

// localCopy is where import id's first run keeps its copy; none where copies are off, or
// after one could not be kept.
func (s *Service) localCopy(id uuid.UUID) source.LocalCopy {
	if s.CopyRoot == "" || s.CopyLimit <= 0 {
		return source.LocalCopy{}
	}
	if why, failed := s.copyFailed.Load(id); failed && why != source.ErrCopyFull {
		return source.LocalCopy{}
	}
	return source.LocalCopy{Dir: filepath.Join(s.CopyRoot, id.String()), Limit: s.CopyLimit, Failed: func(err error) { s.copyStopped(id, err) }}
}

// copyStopped records why nothing more is saved for import id, in one log line. A full
// copy stays to resume from; one the disk refused goes, and its space with it.
func (s *Service) copyStopped(id uuid.UUID, err error) {
	full := errors.Is(err, source.ErrCopyFull)
	why := source.ErrCopyFull
	if !full {
		why = errors.New("the disk refused it")
		// The system's own words, never the path.
		var code syscall.Errno
		if errors.As(err, &code) {
			why = errors.New(code.Error())
		}
	}
	if _, told := s.copyFailed.Swap(id, why); !told {
		s.d.Log.Warn("import goes on without saving more to its local copy", "import_id", id, "reason", why.Error())
	}
	if !full {
		_ = os.RemoveAll(filepath.Join(s.CopyRoot, id.String()))
	}
}

// dropCopy deletes import id's local copy, if any.
func (s *Service) dropCopy(id uuid.UUID) {
	s.copyFailed.Delete(id)
	if s.CopyRoot == "" {
		return
	}
	if err := os.RemoveAll(filepath.Join(s.CopyRoot, id.String())); err != nil {
		s.d.Log.Warn("remove an import's local copy", "import_id", id, "error", err)
	}
}

// sweepCopies removes every local copy whose import is gone or can no longer resume: one
// that isn't running, paused or failed, or has lost its credentials.
func (s *Service) sweepCopies(ctx context.Context) error {
	if s.CopyRoot == "" {
		return nil
	}
	ents, err := os.ReadDir(s.CopyRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var found []uuid.UUID
	for _, e := range ents {
		if id, err := uuid.Parse(e.Name()); err == nil && e.IsDir() {
			found = append(found, id)
		}
	}
	if len(found) == 0 {
		return nil
	}
	keep, err := pgxCollect[uuid.UUID](s.d.DB.Pool.Query(ctx, `SELECT id FROM imports WHERE id = ANY($1)
		AND status IN ('running', 'paused', 'failed') AND credentials_enc IS NOT NULL`, found))
	if err != nil {
		return err
	}
	kept := make(map[uuid.UUID]bool, len(keep))
	for _, id := range keep {
		kept[id] = true
	}
	for _, id := range found {
		if !kept[id] {
			s.dropCopy(id)
		}
	}
	return nil
}
