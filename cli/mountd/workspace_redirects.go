//go:build linux || darwin

package mountd

import (
	"errors"
	"fmt"
	"sort"

	"gitslice.io/gitslice/client/lazyfs"
)

func (w *AttachedWorkspace) redirectManager() *RedirectManager {
	w.moveMu.RLock()
	rec := w.rec
	w.moveMu.RUnlock()

	w.metaMu.Lock()
	if w.redirects == nil {
		w.redirects = NewRedirectManager(w.env.MountsRoot, rec, w.layer)
	} else {
		w.redirects.setRecord(rec)
	}
	mgr := w.redirects
	w.metaMu.Unlock()
	return mgr
}

func (w *AttachedWorkspace) hasRedirects() bool {
	w.moveMu.RLock()
	n := len(w.rec.Redirects)
	w.moveMu.RUnlock()
	return n > 0
}

func countNonRedirectEdits(redirects []Redirect, edits []lazyfs.Edit) int {
	if len(redirects) == 0 {
		return len(edits)
	}
	n := 0
	for _, edit := range edits {
		if IsRedirectedPath(redirects, edit.Path) {
			continue
		}
		n++
	}
	return n
}

func (w *AttachedWorkspace) teardownBindMounts() {
	// Never acquire w.moveMu here: Unmount must not block behind an in-progress
	// rebase or switch. RedirectManager maintains its own mutex-protected copy
	// of the configured redirects and active bind mounts.
	w.metaMu.RLock()
	mgr := w.redirects
	w.metaMu.RUnlock()
	if mgr == nil {
		return
	}
	for _, err := range mgr.TeardownBindMounts() {
		if w.logf != nil {
			w.logf("teardown redirect: %v", err)
		}
	}
}

func (w *AttachedWorkspace) applyAllRedirects() []RedirectStatus {
	w.redirectMu.Lock()
	defer w.redirectMu.Unlock()
	w.moveMu.RLock()
	configured := append([]Redirect(nil), w.rec.Redirects...)
	w.moveMu.RUnlock()
	mgr := w.redirectManager()
	statuses := make([]RedirectStatus, 0, len(configured))
	for _, r := range configured {
		statuses = append(statuses, mgr.Apply(r, w.invalidatePaths))
	}
	return statuses
}

func (w *AttachedWorkspace) listRedirects() []RedirectStatus {
	w.moveMu.RLock()
	configured := append([]Redirect(nil), w.rec.Redirects...)
	w.moveMu.RUnlock()
	mgr := w.redirectManager()
	statuses := make([]RedirectStatus, 0, len(configured))
	for _, r := range configured {
		statuses = append(statuses, mgr.Inspect(r, true))
	}
	return statuses
}

func (w *AttachedWorkspace) handleRedirectApply(req ControlRequest, reply *ControlReply) error {
	if req.Redirect == nil {
		reply.Redirects = w.applyAllRedirects()
		return nil
	}
	w.redirectMu.Lock()
	defer w.redirectMu.Unlock()

	w.moveMu.RLock()
	rec := w.rec
	existing := append([]Redirect(nil), w.rec.Redirects...)
	w.moveMu.RUnlock()

	norm, err := ValidateRedirect(rec, *req.Redirect)
	if err != nil {
		return err
	}
	if err := CheckRedirectOverlap(existing, norm.Path); err != nil {
		return err
	}
	mgr := w.redirectManager()
	st := mgr.Apply(norm, w.invalidatePaths)
	if st.State != RedirectStateOK {
		if st.Error != "" {
			return errors.New(st.Error)
		}
		return fmt.Errorf("redirect %s could not be applied (state: %s)", norm.Path, st.State)
	}

	w.moveMu.Lock()
	updated := false
	for i := range w.rec.Redirects {
		if w.rec.Redirects[i].Path == norm.Path {
			w.rec.Redirects[i] = norm
			updated = true
			break
		}
	}
	if !updated {
		w.rec.Redirects = append(w.rec.Redirects, norm)
		sort.Slice(w.rec.Redirects, func(i, j int) bool {
			return w.rec.Redirects[i].Path < w.rec.Redirects[j].Path
		})
	}
	recCopy := w.rec
	writeErr := WriteRecord(w.env.MountsRoot, w.rec)
	w.moveMu.Unlock()
	w.metaMu.RLock()
	if w.redirects != nil {
		w.redirects.setRecord(recCopy)
	}
	w.metaMu.RUnlock()
	if writeErr != nil {
		return writeErr
	}
	reply.Redirects = w.listRedirects()
	return nil
}

func (w *AttachedWorkspace) handleRedirectRemove(req ControlRequest, reply *ControlReply) error {
	rawPath := ""
	if req.Redirect != nil {
		rawPath = req.Redirect.Path
	} else if len(req.Paths) > 0 {
		rawPath = req.Paths[0]
	}
	rel, err := NormalizeRedirectPath(rawPath)
	if err != nil {
		return err
	}
	w.redirectMu.Lock()
	defer w.redirectMu.Unlock()

	w.moveMu.RLock()
	var found *Redirect
	for _, r := range w.rec.Redirects {
		if r.Path == rel {
			copied := r
			found = &copied
			break
		}
	}
	w.moveMu.RUnlock()
	if found == nil {
		return fmt.Errorf("no redirect configured for %s", rel)
	}

	mgr := w.redirectManager()
	if err := mgr.Remove(*found, w.invalidatePaths); err != nil {
		return err
	}

	w.moveMu.Lock()
	filtered := make([]Redirect, 0, len(w.rec.Redirects))
	for _, r := range w.rec.Redirects {
		if r.Path != rel {
			filtered = append(filtered, r)
		}
	}
	w.rec.Redirects = filtered
	recCopy := w.rec
	writeErr := WriteRecord(w.env.MountsRoot, w.rec)
	w.moveMu.Unlock()
	w.metaMu.RLock()
	if w.redirects != nil {
		w.redirects.setRecord(recCopy)
	}
	w.metaMu.RUnlock()
	if writeErr != nil {
		return writeErr
	}
	reply.Redirects = w.listRedirects()
	return nil
}
