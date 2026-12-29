package browse

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// webAppRoutePrefixes are the first path segments of the web app's routes
// (web/src/routes/router.tsx). Browse targets starting with one are passed
// through as pages; anything else is treated as a slice ref or source path.
var webAppRoutePrefixes = map[string]bool{
	"slices": true, "cs": true, "changesets": true, "conversations": true,
	"runs": true, "doc": true, "blogs": true, "claims": true, "login": true, "cli-login": true,
}

func isBareRunID(s string) bool {
	var rest string
	switch {
	case strings.HasPrefix(s, "wrun_"):
		rest = strings.TrimPrefix(s, "wrun_")
	case strings.HasPrefix(s, "run_"):
		rest = strings.TrimPrefix(s, "run_")
	default:
		return false
	}
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// browseTarget is a resolved gs browse target: either a raw web page route, or
// a slice (plus optional absolute path) that maps to the slice page.
type browseTarget struct {
	route   string
	account string
	slice   string
	path    string
}

func (t browseTarget) webRoute() string {
	if t.account == "" {
		return t.route
	}
	route := "slices/" + url.PathEscape(t.account) + "/" + url.PathEscape(t.slice)
	if t.path != "" {
		route += "?path=" + url.QueryEscape(t.path)
	}
	return route
}

func runBrowse(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, webURL, rawTarget, rawPath string, printOnly bool) error {
	target, err := resolveBrowseTarget(app, deps, ctx, rawTarget, rawPath)
	if err != nil {
		return err
	}
	link, err := clibase.WebRouteURL(webURL, target.webRoute())
	if err != nil {
		return err
	}
	if !opts.Quiet {
		for _, note := range browseNotes(app, deps, ctx, target) {
			fmt.Fprintln(app.Stderr(), note)
		}
	}
	if printOnly {
		fmt.Fprintln(app.Stdout(), link)
		return nil
	}
	if err := OpenBrowserURL(link); err != nil {
		hint := "Run gs browse --print"
		if strings.TrimSpace(rawTarget) != "" {
			hint += " " + rawTarget
		}
		hint += " to print the URL."
		return clibase.UserError("browser_open_failed", "could not open browser: "+err.Error(), hint)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stderr(), "opened %s\n", link)
	return nil
}

// browseChangesetHandle asks the server for a changeset and returns its
// shareable id. When the server cannot be asked, the id is used as typed.
func browseChangesetHandle(app clibase.App, deps Deps, ctx context.Context, id string) (string, error) {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		fmt.Fprintf(app.Stderr(), "note: not signed in, so changeset %s was not checked.\n", id)
		return id, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cs, err := getChangeset(app, deps, lookupCtx, cfg, id)
	switch grpcstatus.Code(err) {
	case codes.OK:
		handle := clibase.FirstNonEmpty(displayChangesetID(cs), cs.Id)
		if _, commitShaped := model.CommitIDLookupPrefix(id); commitShaped && !sameChangesetSelector(id, cs.Id) {
			fmt.Fprintf(app.Stderr(), "%s is the commit changeset %s landed as; linking the changeset.\n", id, handle)
		}
		return handle, nil
	case codes.NotFound:
		return "", clibase.UserError("changeset_not_found", "no changeset or landed commit "+id, "Check the id with gs cs list; gs prints changesets as 10 hex characters.")
	case codes.PermissionDenied, codes.Unauthenticated:
		return "", clibase.UserError("changeset_not_visible", "changeset "+id+" is in a slice you cannot read", "Sign in with gs auth login, or ask the slice's owner for access.")
	default:
		fmt.Fprintf(app.Stderr(), "warning: could not check changeset %s: %v\n", id, err)
		return id, nil
	}
}

func getChangeset(app clibase.App, deps Deps, ctx context.Context, cfg workspace.UserConfig, changesetID string) (*corev1.Changeset, error) {
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return corev1.NewChangesetServiceClient(conn).GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID})
}

// resolveBrowseTarget maps what the user typed to a real web app location.
func resolveBrowseTarget(app clibase.App, deps Deps, ctx context.Context, rawTarget, rawPath string) (browseTarget, error) {
	target := strings.TrimSpace(rawTarget)
	pathArg := strings.TrimSpace(rawPath)

	// 1. Reject full URLs.
	if strings.Contains(target, "://") {
		return browseTarget{}, clibase.UserError("invalid_args", "gs browse takes a slice, path, or page, not a full URL", "Pass account/slice, //account/path, or a page such as cs/<id>.")
	}

	// No target: --path alone, the workspace slice, or the web home page.
	if target == "" {
		if pathArg != "" {
			return browseTargetForPath(app, deps, ctx, pathArg)
		}
		if ws, err := app.ReadWorkspaceConfig(); err == nil && ws.Account != "" && ws.Slice != "" {
			return browseTarget{account: ws.Account, slice: ws.Slice}, nil
		}
		return browseTarget{route: ""}, nil
	}

	// 2. "//..." is unambiguously a depot path (even if the first segment
	// matches a web route such as //doc/foo or //slices/foo).
	if strings.HasPrefix(target, "//") {
		if pathArg != "" {
			return browseTarget{}, clibase.UserError("invalid_args", "--path needs a slice target", "Use gs browse account/slice --path //account/path, or pass the path as the target.")
		}
		return browseTargetForPath(app, deps, ctx, target)
	}

	// 3. Explicit --path requires target to be a slice ref (account/slice or
	// legacy account:slice).
	if pathArg != "" {
		ref, err := clibase.ParseSliceRef(target)
		if err != nil {
			return browseTarget{}, clibase.UserError("invalid_args", "--path needs a slice target", "Use gs browse account/slice --path //account/path, or pass the path as the target.")
		}
		abs, err := browseAbsolutePath(app, pathArg)
		if err != nil {
			return browseTarget{}, err
		}
		return browseTarget{account: ref.Account, slice: ref.Slice, path: abs}, nil
	}

	// 4. Legacy account:slice.
	if strings.Contains(target, ":") {
		ref, err := clibase.ParseSliceRef(target)
		if err != nil {
			return browseTarget{}, err
		}
		return browseTarget{account: ref.Account, slice: ref.Slice}, nil
	}

	// 5. Web app route prefix.
	first := strings.SplitN(strings.TrimLeft(strings.SplitN(target, "?", 2)[0], "/"), "/", 2)[0]
	if webAppRoutePrefixes[first] {
		route := strings.TrimLeft(target, "/")
		parts := strings.Split(strings.SplitN(route, "?", 2)[0], "/")
		if parts[0] == "slices" && len(parts) >= 3 && parts[1] != "" && parts[2] != "" && parts[2] != "new" {
			return browseTarget{route: route, account: parts[1], slice: parts[2], path: browseRoutePathParam(route)}, nil
		}
		if parts[0] == "cs" && len(parts) == 2 && parts[1] != "" {
			// Check the changeset exists before handing out its link, and use
			// its own id (a landed commit's id also finds it).
			handle, err := browseChangesetHandle(app, deps, ctx, parts[1])
			if err != nil {
				return browseTarget{}, err
			}
			query := ""
			if i := strings.Index(route, "?"); i >= 0 {
				query = route[i:]
			}
			return browseTarget{route: "cs/" + handle + query}, nil
		}
		return browseTarget{route: route}, nil
	}

	// 6. Legacy single-slash depot path (/account/path).
	if strings.HasPrefix(target, "/") {
		return browseTargetForPath(app, deps, ctx, target)
	}

	// 7. Local workspace path: explicit ./ or ../ prefix, or an existing file
	// or directory inside a workspace.
	if target == "." || target == ".." || strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
		return browseTargetForPath(app, deps, ctx, target)
	}
	if _, wsErr := workspace.FindRoot(app.Cwd()); wsErr == nil {
		if _, statErr := os.Stat(filepath.Join(app.Cwd(), filepath.FromSlash(target))); statErr == nil {
			return browseTargetForPath(app, deps, ctx, target)
		}
	}

	// 7b. Bare automation/check run IDs (arun_... / run_...) open /runs/<id>.
	idPart, rawQuery, hasQuery := strings.Cut(target, "?")
	if !strings.Contains(idPart, "/") && isBareRunID(idPart) {
		route := "runs/" + url.PathEscape(idPart)
		if hasQuery {
			route += "?" + rawQuery
		}
		return browseTarget{route: route}, nil
	}

	// 8. Canonical account/slice handle when both segments are valid slugs.
	if ref, err := clibase.ParseSliceRef(target); err == nil {
		return browseTarget{account: ref.Account, slice: ref.Slice}, nil
	}

	// 9. Fallback: treat as a workspace-relative source path (produces helpful
	// error outside a workspace).
	return browseTargetForPath(app, deps, ctx, target)
}

func browseRoutePathParam(route string) string {
	parts := strings.SplitN(route, "?", 2)
	if len(parts) < 2 {
		return ""
	}
	values, err := url.ParseQuery(parts[1])
	if err != nil {
		return ""
	}
	p := values.Get("path")
	if strings.HasPrefix(p, "//") {
		if canonical, err := paths.CanonicalPrefix(p); err == nil {
			return canonical
		}
	}
	return p
}

// browseAbsolutePath turns a depot path (//account/... or legacy /account/...)
// or workspace-relative path into an internal canonical single-slash path.
func browseAbsolutePath(app clibase.App, p string) (string, error) {
	if strings.HasPrefix(p, "/") {
		canonical, err := paths.CanonicalPrefix(p)
		if err != nil {
			return "", clibase.UserError("invalid_path", err.Error(), "Pass a path like //account/dir/file.go.")
		}
		return canonical, nil
	}
	root, err := workspace.FindRoot(app.Cwd())
	if err != nil {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("%q is not a slice (account/slice), a depot path (//account/...), or a web page", p),
			"Relative paths only work inside a gs workspace. Examples: gs browse heibot/home, gs browse //heibot/pricing, gs browse cs/<id>.")
	}
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(app.Cwd(), p)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", clibase.UserError("invalid_path", fmt.Sprintf("%q is outside the current workspace", p), "Pass a depot path such as //account/dir instead.")
	}
	if ws, wsErr := app.ReadWorkspaceConfig(); wsErr == nil && workspace.IsFlat(ws) {
		prefix := workspace.EffectiveRootPrefix(ws)
		if rel == "." {
			return prefix, nil
		}
		canonical, err := paths.CanonicalPrefix(prefix + "/" + filepath.ToSlash(rel))
		if err != nil {
			return "", clibase.UserError("invalid_path", err.Error(), "Pass a path inside the workspace's account directory.")
		}
		return canonical, nil
	}
	canonical, err := paths.CanonicalPrefix("/" + filepath.ToSlash(rel))
	if err != nil {
		return "", clibase.UserError("invalid_path", err.Error(), "Pass a path inside the workspace's account directory.")
	}
	return canonical, nil
}

// browseTargetForPath picks the slice to show a path in: the current
// workspace's slice if it includes the path, else the most specific slice of
// the path's account that includes it, else that account's home slice (which
// covers the whole account).
func browseTargetForPath(app clibase.App, deps Deps, ctx context.Context, p string) (browseTarget, error) {
	abs, err := browseAbsolutePath(app, p)
	if err != nil {
		return browseTarget{}, err
	}
	account := strings.SplitN(strings.TrimPrefix(abs, "/"), "/", 2)[0]
	if ws, err := app.ReadWorkspaceConfig(); err == nil && ws.Account != "" && paths.InAnyPrefix(ws.IncludedPaths, abs) {
		return browseTarget{account: ws.Account, slice: ws.Slice, path: abs}, nil
	}
	out := browseTarget{account: account, slice: "home", path: abs}
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return out, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := app.DialServer(lookupCtx, cfg.ServerAddr)
	if err != nil {
		return out, nil
	}
	defer conn.Close()
	slices, err := listAllSlices(deps.authContext(lookupCtx, cfg), corev1.NewSliceServiceClient(conn), account)
	if err != nil {
		return out, nil
	}
	best := -1
	for _, sl := range slices {
		for _, prefix := range sl.GetDefinition().GetIncludedPaths() {
			if paths.Contains(prefix, abs) && len(strings.TrimRight(prefix, "/")) > best {
				best = len(strings.TrimRight(prefix, "/"))
				out.slice = sl.GetRef().GetSlice()
			}
		}
	}
	return out, nil
}

func listAllSlices(ctx context.Context, client corev1.SliceServiceClient, account string) ([]*corev1.Slice, error) {
	var all []*corev1.Slice
	cursor := ""
	for {
		page, err := client.ListSlices(ctx, &corev1.ListSlicesRequest{Account: account, Cursor: cursor, PageSize: 100})
		if err != nil {
			return nil, err
		}
		all = append(all, page.GetSlices()...)
		if page.GetNextCursor() == "" {
			return all, nil
		}
		cursor = page.GetNextCursor()
	}
}

// browseNotes checks a slice link before it is shared. Every note goes to
// stderr so stdout stays just the URL. Checks are best effort (5s).
func browseNotes(app clibase.App, deps Deps, ctx context.Context, t browseTarget) []string {
	if t.account == "" {
		return nil
	}
	name := t.account + "/" + t.slice
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return []string{fmt.Sprintf("note: not signed in, so %s was not checked. If it is private, the link only works for signed-in members of %s.", name, t.account)}
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := app.DialServer(lookupCtx, cfg.ServerAddr)
	if err != nil {
		return []string{fmt.Sprintf("note: could not reach %s to check %s: %v", cfg.ServerAddr, name, err)}
	}
	defer conn.Close()
	authCtx := deps.authContext(lookupCtx, cfg)
	sl, err := corev1.NewSliceServiceClient(conn).ResolveSlice(authCtx, &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: t.account, Slice: t.slice},
	})
	if err != nil {
		switch grpcstatus.Code(err) {
		case codes.NotFound, codes.PermissionDenied, codes.Unauthenticated:
			return []string{fmt.Sprintf("warning: slice %s does not exist or is not visible to you; the link will not work. Check the name with gs slice list %s.", name, t.account)}
		}
		return []string{fmt.Sprintf("note: could not check %s: %v", name, err)}
	}
	var notes []string
	if t.path != "" {
		sliceRef := &corev1.SliceRef{Account: t.account, Slice: t.slice}
		commitID := sl.GetHeadCommitId()
		if commitID == "" {
			if ref, err := corev1.NewRepositoryServiceClient(conn).GetRef(authCtx, &corev1.GetRefRequest{
				RefName: model.DefaultTargetRef,
				Slice:   sliceRef,
			}); err == nil {
				commitID = ref.GetCommitId()
			}
		}
		if commitID != "" {
			_, err := corev1.NewRepositoryServiceClient(conn).ResolvePath(authCtx, &corev1.ResolvePathRequest{
				CommitId: commitID,
				Path:     t.path,
				Slice:    sliceRef,
			})
			if grpcstatus.Code(err) == codes.NotFound {
				notes = append(notes, fmt.Sprintf("warning: %s does not exist in %s at the latest published commit (unsubmitted or still-publishing changes are not visible yet).", clibase.FormatDepotPath(t.path), name))
			}
		}
	}
	if sl.GetDefinition().GetVisibility() == "private" {
		notes = append(notes, fmt.Sprintf("note: %s is private: the link only works for signed-in members of %s; others see a sign-in prompt.\n"+
			"      To share it with anyone: gs slice update %s/%s --visibility public", name, t.account, t.account, t.slice))
	}
	return notes
}

func displayChangesetID(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	return model.ShortChangesetID(cs.Id)
}

func sameChangesetSelector(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	aBody, aOK := changesetSelectorBody(a)
	bBody, bOK := changesetSelectorBody(b)
	if !aOK || !bOK {
		return false
	}
	return strings.HasPrefix(aBody, bBody) || strings.HasPrefix(bBody, aBody)
}

func changesetSelectorBody(selector string) (string, bool) {
	prefix, ok := model.ChangesetIDLookupPrefix(selector)
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(prefix, "cs_"), true
}

// ValidateBrowserURL checks that rawURL is a safe http/https URL suitable for
// passing to a platform browser launcher.
func ValidateBrowserURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("browser URL is empty")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("browser URL must not start with '-'")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", fmt.Errorf("browser URL contains control characters")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid browser URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("browser URL must use http or https")
	}
	if strings.TrimSpace(parsed.Host) == "" || strings.HasPrefix(parsed.Host, "-") {
		return "", fmt.Errorf("browser URL must include a valid host")
	}
	return parsed.String(), nil
}

var (
	openBrowserMu sync.RWMutex
	openBrowserFn = openBrowserURLPlatform
)

// SetOpenBrowserForTest overrides the platform browser launcher used by
// OpenBrowserURL (after URL validation) and returns a restore function.
func SetOpenBrowserForTest(fn func(safeURL string) error) func() {
	openBrowserMu.Lock()
	prev := openBrowserFn
	if fn == nil {
		openBrowserFn = openBrowserURLPlatform
	} else {
		openBrowserFn = fn
	}
	openBrowserMu.Unlock()
	return func() {
		openBrowserMu.Lock()
		openBrowserFn = prev
		openBrowserMu.Unlock()
	}
}

// OpenBrowserURL validates rawURL and opens it in the user's default browser.
func OpenBrowserURL(rawURL string) error {
	safeURL, err := ValidateBrowserURL(rawURL)
	if err != nil {
		return err
	}
	openBrowserMu.RLock()
	fn := openBrowserFn
	openBrowserMu.RUnlock()
	return fn(safeURL)
}

func openBrowserURLPlatform(safeURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", safeURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", safeURL)
	default:
		cmd = exec.Command("xdg-open", safeURL)
	}
	return cmd.Start()
}
