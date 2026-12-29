package modelserve

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const sandboxExec = "/usr/bin/sandbox-exec"

func HostRuntimeEnabled() bool {
	if strings.TrimSpace(strings.ToLower(os.Getenv(EnvHostRuntime))) != "enabled" {
		return false
	}
	return hostRuntimeSupported()
}

func hostRuntimeSupported() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := os.Stat(sandboxExec)
	return err == nil
}

func hostPlatform() string { return runtime.GOOS + "/" + runtime.GOARCH }

type sandboxProfile struct {
	Work    string
	Program string

	Reads []string

	Execs []string

	DenyReads []string

	CacheDirs []string

	WriteDirs []string

	NoLinkDirs []string

	DenyWrites []string

	SocketDir string

	SeatSocketDir string

	Network     bool
	AllowTTYDev bool
}

func sbplQuote(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

func sbplSubpaths(dirs []string) string {
	var b strings.Builder
	for _, dir := range dirs {
		if dir != "" {
			fmt.Fprintf(&b, " (subpath %s)", sbplQuote(dir))
		}
	}
	return b.String()
}

func isWithin(path, dir string) bool {
	relative, err := filepath.Rel(dir, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, "../") && !filepath.IsAbs(relative)
}

func (profile sandboxProfile) allowed() []string {
	allowed := append([]string{profile.Work, profile.Program, profile.SocketDir}, profile.Reads...)
	allowed = append(allowed, profile.Execs...)
	allowed = append(allowed, profile.CacheDirs...)
	return append(allowed, profile.WriteDirs...)
}

func (profile sandboxProfile) Validate() error {
	for _, dir := range profile.allowed() {
		if dir == "" {
			continue
		}
		if dir == "/" {
			return failf(CodeRuntimeUnavailable, false, "the host sandbox would open the whole disk")
		}
		for _, denied := range profile.DenyReads {
			if denied != "" && isWithin(denied, dir) {
				return failf(CodeRuntimeUnavailable, false, "the host sandbox would open %s (it contains %s)", dir, denied)
			}
		}
	}
	return nil
}

func (profile sandboxProfile) metadataPaths() []string {
	seen := map[string]bool{}
	paths := []string{}
	for _, dir := range append(profile.allowed(), "/etc", "/var", "/tmp", "/private/var", "/private/tmp", "/opt", "/usr/local") {
		for parent := dir; parent != "" && parent != "/" && parent != "."; parent = filepath.Dir(parent) {
			if !seen[parent] {
				seen[parent] = true
				paths = append(paths, parent)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

func (profile sandboxProfile) Render() string {
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n(import \"system.sb\")\n(system-graphics)\n")

	b.WriteString("(deny mach-register)\n(deny lsopen)\n(deny appleevent-send)\n")
	b.WriteString("(deny mach-lookup (xpc-service-name-prefix \"\"))\n")
	b.WriteString("(allow mach-lookup (xpc-service-name \"com.apple.MTLCompilerService\"))\n")
	b.WriteString("(allow process-fork)\n(allow signal (target same-sandbox))\n")
	execs := append([]string{profile.Program}, profile.Execs...)
	fmt.Fprintf(&b, "(allow process-exec process-exec-interpreter%s)\n", sbplSubpaths(execs))
	fmt.Fprintf(&b, "(allow file-map-executable%s)\n", sbplSubpaths(execs))
	reads := append([]string{profile.Work, profile.SocketDir}, execs...)
	reads = append(reads, profile.Reads...)
	reads = append(reads, profile.CacheDirs...)
	reads = append(reads, profile.WriteDirs...)
	b.WriteString("(allow file-read-metadata (literal \"/\")")
	for _, parent := range profile.metadataPaths() {
		fmt.Fprintf(&b, " (literal %s)", sbplQuote(parent))
	}
	fmt.Fprintf(&b, "%s)\n", sbplSubpaths(reads))
	fmt.Fprintf(&b, "(allow file-read* file-test-existence (literal \"/\") (literal \"/private\") (subpath \"/private/etc\")%s", sbplSubpaths(reads))
	b.WriteString(` (literal "/dev/null") (literal "/dev/zero") (literal "/dev/random") (literal "/dev/urandom") (literal "/dev/dtracehelper") (literal "/dev/autofs_nowait"))` + "\n")
	writes := append([]string{profile.Work, profile.SocketDir}, profile.CacheDirs...)
	writes = append(writes, profile.WriteDirs...)
	fmt.Fprintf(&b, "(allow file-write*%s (literal \"/dev/null\") (literal \"/dev/dtracehelper\"))\n", sbplSubpaths(writes))
	if len(profile.DenyWrites) > 0 {

		fmt.Fprintf(&b, "(deny file-write*%s)\n", sbplSubpaths(profile.DenyWrites))
	}
	if len(profile.CacheDirs) > 0 {

		fmt.Fprintf(&b, "(allow file-issue-extension (require-all (extension-class \"com.apple.app-sandbox.read-write\" \"com.apple.app-sandbox.read\") (require-any%s)))\n", sbplSubpaths(profile.CacheDirs))
	}
	if linkless := append(append([]string{}, profile.CacheDirs...), profile.NoLinkDirs...); len(linkless) > 0 {

		fmt.Fprintf(&b, "(deny file-write-create (require-all (vnode-type SYMLINK) (require-any%s)))\n", sbplSubpaths(linkless))
		fmt.Fprintf(&b, "(deny file-link (require-any%s))\n", sbplSubpaths(linkless))
	}
	b.WriteString("(allow file-ioctl (literal \"/dev/dtracehelper\"))\n")
	b.WriteString("(allow ipc-posix-sem ipc-posix-shm)\n")
	if profile.AllowTTYDev {
		b.WriteString("(allow file-read* file-write* (regex #\"^/dev/tty\"))\n")
	}
	if profile.Network {
		b.WriteString("(system-network)\n(allow network-outbound)\n(allow system-socket)\n")
		return b.String()
	}
	b.WriteString("(deny network*)\n")
	if profile.SocketDir != "" {
		socket := sbplQuote(profile.SocketDir)
		fmt.Fprintf(&b, "(allow network-bind network-inbound (local unix-socket (subpath %s)))\n", socket)
		fmt.Fprintf(&b, "(allow network-outbound (remote unix-socket (subpath %s)))\n", socket)
	}
	if profile.SeatSocketDir != "" {
		fmt.Fprintf(&b, "(allow network-outbound (remote unix-socket (subpath %s)))\n", sbplQuote(profile.SeatSocketDir))
	}
	return b.String()
}

var packagePrefixes = []string{"/opt/homebrew", "/usr/local", "/opt/local"}

var packageCodeDirs = []string{"bin", "opt", "Cellar", "lib", "Frameworks", "share", "libexec"}

func toolRoots(path string) []string {
	resolved := realPath(path)
	for _, prefix := range packagePrefixes {
		if isWithin(resolved, prefix) {
			roots := make([]string, 0, len(packageCodeDirs))
			for _, dir := range packageCodeDirs {
				roots = append(roots, filepath.Join(prefix, dir))
			}
			return roots
		}
	}
	if root := pythonRoot(resolved); root != "" {
		return []string{root}
	}
	return []string{filepath.Dir(resolved)}
}

var cacheIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func programCacheIDs(paths ...string) []string {
	ids := []string{"org.python.python"}
	for _, path := range paths {
		if path == "" {
			continue
		}
		if id := filepath.Base(realPath(path)); cacheIDPattern.MatchString(id) && !strings.HasPrefix(id, "com.apple.") {
			ids = appendUnique(ids, id)
		}
	}
	return ids
}

func metalCacheDirs(ids []string) []string {
	cache := darwinUserCacheDir()
	if cache == "" {
		return nil
	}
	dirs := []string{}
	for _, id := range ids {
		if !cacheIDPattern.MatchString(id) {
			continue
		}
		for _, name := range []string{"com.apple.metal", "com.apple.metalfe", "com.apple.gpuarchiver"} {
			dirs = append(dirs, filepath.Join(cache, id, name))
		}
	}
	return dirs
}

type metalCache struct {
	dirs  []string
	env   map[string]string
	owned []string
}

func metalCachePrefix(stateKey string) string {
	return "beam-serve-" + stateKey + "-"
}

func keptMetalSuffix(prefix, key string) string {
	return prefix + "p" + key[:32]
}

var keptMetalPattern = regexp.MustCompile(`^p[0-9a-f]{32}$`)

func sharedMetalCache() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(EnvSharedMetalCache)), "enabled")
}

func newMetalCache(prefix, scope string, executables []string) (metalCache, error) {
	if runtime.GOOS != "darwin" {
		return metalCache{}, nil
	}
	if sharedMetalCache() {
		dirs := metalCacheDirs(programCacheIDs(executables...))
		return metalCache{dirs: dirs}, prepareCacheDirs(dirs)
	}
	cache, err := metalCacheFolders(prefix+scope, func(string) bool { return true })
	cache.owned = cache.dirs
	if err != nil {
		cache.remove()
		return metalCache{}, err
	}
	return cache, nil
}

func keptMetalCache(suffix string, inUse bool, executables []string) (metalCache, error) {
	if runtime.GOOS != "darwin" {
		return metalCache{}, nil
	}
	if sharedMetalCache() {
		dirs := metalCacheDirs(programCacheIDs(executables...))
		return metalCache{dirs: dirs}, prepareCacheDirs(dirs)
	}
	temp := darwinUserTempDir()
	cache, err := metalCacheFolders(suffix, func(root string) bool { return !inUse && root == temp })
	if err != nil {
		return metalCache{}, err
	}
	if !inUse && len(cache.dirs) > 0 {
		removeLinks(cache.dirs[0])
	}
	return cache, nil
}

func metalCacheFolders(suffix string, reset func(root string) bool) (metalCache, error) {
	if !cacheIDPattern.MatchString(suffix) || strings.ContainsAny(suffix, "/.") {
		return metalCache{}, failf(CodeRuntimeUnavailable, false, "invalid Metal cache folder name %q", suffix)
	}
	cache := metalCache{env: map[string]string{"DIRHELPER_USER_DIR_SUFFIX": suffix}}
	for _, root := range []string{darwinUserCacheDir(), darwinUserTempDir()} {
		if root == "" {
			continue
		}
		dir := filepath.Join(root, suffix)
		if info, err := os.Lstat(dir); reset(root) || (err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0)) {
			_ = removeTree(dir)
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
			return cache, failf(CodeRuntimeUnavailable, true, "create the Metal cache folder %s: %v", dir, err)
		}
		cache.dirs = append(cache.dirs, dir)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return cache, failf(CodeRuntimeUnavailable, false, "the Metal cache folder %s is not a plain folder", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return cache, failf(CodeRuntimeUnavailable, true, "the Metal cache folder %s: %v", dir, err)
		}
	}
	return cache, nil
}

func (c metalCache) remove() {
	for _, dir := range c.owned {
		_ = os.RemoveAll(dir)
	}
}

func removeMetalCaches(prefix string) {
	if runtime.GOOS != "darwin" {
		return
	}
	for _, root := range []string{darwinUserCacheDir(), darwinUserTempDir()} {
		if root == "" {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(root, prefix+"*"))
		for _, match := range matches {
			if !keptMetalPattern.MatchString(strings.TrimPrefix(filepath.Base(match), prefix)) {
				_ = removeTree(match)
			}
		}
	}
}

func prepareCacheDirs(dirs []string) error {
	cache := darwinUserCacheDir()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return failf(CodeRuntimeUnavailable, true, "create the Metal cache folder %s: %v", dir, err)
		}
		for path := dir; cache != "" && isWithin(path, cache) && path != cache; path = filepath.Dir(path) {
			info, err := os.Lstat(path)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return failf(CodeRuntimeUnavailable, false, "the Metal cache folder %s is not a plain folder", path)
			}
		}
	}
	return nil
}

func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

var (
	userCacheOnce sync.Once
	userCacheDir  string
	userTempOnce  sync.Once
	userTempDir   string
)

func darwinUserCacheDir() string {
	userCacheOnce.Do(func() { userCacheDir = darwinConf("DARWIN_USER_CACHE_DIR") })
	return userCacheDir
}

func darwinUserTempDir() string {
	userTempOnce.Do(func() { userTempDir = darwinConf("DARWIN_USER_TEMP_DIR") })
	return userTempDir
}

func darwinConf(name string) string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	cmd := exec.Command("/usr/bin/getconf", name)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(string(output))
	if value == "" || !filepath.IsAbs(value) {
		return ""
	}
	return realPath(value)
}

type hostEnvironments struct {
	directory string

	sandbox   bool
	denyReads []string
	mu        sync.Mutex
	building  map[string]chan struct{}
}

func (envs *hostEnvironments) lock(ctx context.Context, digest string) (func(), error) {
	envs.mu.Lock()
	if envs.building == nil {
		envs.building = map[string]chan struct{}{}
	}
	slot := envs.building[digest]
	if slot == nil {
		slot = make(chan struct{}, 1)
		envs.building[digest] = slot
	}
	envs.mu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func hostPython(version string) (string, error) {
	candidates := []string{}
	if configured := strings.TrimSpace(os.Getenv(EnvHostPython)); configured != "" {
		candidates = append(candidates, configured)
	} else {
		if version != "" {
			candidates = append(candidates, "python"+version)
		}
		candidates = append(candidates, "python3")
	}
	shim := false
	for _, name := range candidates {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}

		if resolved := realPath(path); filepath.Dir(resolved) == "/usr/bin" {
			shim = true
			continue
		}
		return path, nil
	}
	if shim {
		return "", failf(CodeRuntimeUnavailable, false, "only the macOS /usr/bin/python3 shim was found: it cannot run in the host sandbox; install Python %s (Homebrew or uv) or set %s", version, EnvHostPython)
	}
	return "", failf(CodeRuntimeUnavailable, false, "no Python %s on this machine (set %s)", version, EnvHostPython)
}

func requirementsDigest(python string, requirements []string) string {
	sorted := append([]string(nil), requirements...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte("python=" + python + "\n" + strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:])[:32]
}

var requirementPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]{0,98}[A-Za-z0-9])?(?:\[[A-Za-z0-9._-]+(?:,[A-Za-z0-9._-]+)*\])?==[A-Za-z0-9][A-Za-z0-9.+!_-]{0,63}$`)

func validRequirement(requirement string) bool {
	return requirementPattern.MatchString(strings.TrimSpace(requirement))
}

func (envs *hostEnvironments) ensure(ctx context.Context, host HostRuntime, progress Progress) (python string, envDir string, err error) {
	interpreter, err := hostPython(host.Python)
	if err != nil {
		return "", "", err
	}
	if len(host.Requirements) == 0 {
		return interpreter, "", nil
	}
	for _, requirement := range host.Requirements {
		if !validRequirement(requirement) {
			return "", "", failf(CodeInputInvalid, false, "host requirement %q is not a pinned name==version", requirement)
		}
	}
	uv := strings.TrimSpace(os.Getenv(EnvHostUV))
	if uv == "" {
		uv = "uv"
	}
	uvPath, err := exec.LookPath(uv)
	if err != nil {
		return "", "", failf(CodeRuntimeUnavailable, false, "uv is needed to build the program's environment (set %s)", EnvHostUV)
	}
	digest := requirementsDigest(interpreter, host.Requirements)
	unlock, err := envs.lock(ctx, digest)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	envDir = filepath.Join(envs.directory, digest)
	python = filepath.Join(envDir, "bin", "python")
	if _, err := os.Stat(filepath.Join(envDir, ".complete")); err == nil {
		return python, envDir, nil
	}
	if progress != nil {
		progress(map[string]any{"phase": "environment", "message": strings.Join(host.Requirements, " ")})
	}
	cache := filepath.Join(envs.directory, ".uv-cache")
	scratch := envDir + ".build"
	_ = os.RemoveAll(envDir)
	_ = os.RemoveAll(scratch)
	for _, dir := range []string{envDir, cache, filepath.Join(scratch, "tmp")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", err
		}
	}
	defer os.RemoveAll(scratch)
	requirements := filepath.Join(scratch, "requirements.txt")
	if err := os.WriteFile(requirements, []byte(strings.Join(host.Requirements, "\n")+"\n"), 0o600); err != nil {
		return "", "", err
	}
	buildCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	run := func(args ...string) error {
		command := args
		if envs.sandbox {
			execs := appendUnique(toolRoots(uvPath), toolRoots(interpreter)...)
			profile := sandboxProfile{Work: realPath(scratch), Execs: appendUnique(execs, realPath(envDir)),
				WriteDirs: []string{realPath(envDir), realPath(cache)}, DenyReads: envs.denyReads, Network: true}
			if err := profile.Validate(); err != nil {
				return err
			}
			file := filepath.Join(scratch, "uv.sb")
			if err := os.WriteFile(file, []byte(profile.Render()), 0o600); err != nil {
				return err
			}
			command = append([]string{sandboxExec, "-f", file}, args...)
		}
		cmd := exec.CommandContext(buildCtx, command[0], command[1:]...)
		cmd.Dir = scratch
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + scratch, "TMPDIR=" + filepath.Join(scratch, "tmp"),
			"UV_CACHE_DIR=" + cache, "UV_NO_CONFIG=1", "UV_PYTHON_DOWNLOADS=never", "LANG=en_US.UTF-8"}
		if output, err := cmd.CombinedOutput(); err != nil {
			return failf(CodeRuntimeUnavailable, true, "%s: %v: %s", filepath.Base(args[1]), err, truncate(strings.TrimSpace(string(output)), 600))
		}
		return nil
	}
	fail := func(err error) (string, string, error) {
		_ = os.RemoveAll(envDir)
		return "", "", err
	}
	if err := run(uvPath, "venv", "--quiet", "--no-config", "--python", interpreter, envDir); err != nil {
		return fail(err)
	}
	if err := run(uvPath, "pip", "install", "--quiet", "--no-config", "--only-binary", ":all:", "--python", python, "-r", requirements); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, ".complete"), []byte("ok\n"), 0o600); err != nil {
		return fail(err)
	}
	return python, envDir, nil
}

func hostCommand(command []string, python, program string) []string {
	resolved := make([]string, 0, len(command))
	for _, arg := range command {
		switch {
		case arg == "{python}":
			resolved = append(resolved, python)
		case !strings.HasPrefix(arg, "-") && !filepath.IsAbs(arg) && safeRelativePath(arg):
			candidate := filepath.Join(program, filepath.FromSlash(arg))
			if _, err := os.Stat(candidate); err == nil {
				resolved = append(resolved, candidate)
			} else {
				resolved = append(resolved, arg)
			}
		default:
			resolved = append(resolved, arg)
		}
	}
	return resolved
}

func hostExecutables(names []string) (dirs []string, roots []string, err error) {
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			return nil, nil, failf(CodeRuntimeUnavailable, false, "%s is not installed on this machine", name)
		}
		if dir := filepath.Dir(path); !contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
		roots = appendUnique(roots, toolRoots(path)...)
	}
	return dirs, roots, nil
}

type processWatch struct {
	root   int
	mu     sync.Mutex
	seen   map[int]string
	reaped bool
}

func newProcessWatch(root int) *processWatch {
	return &processWatch{root: root, seen: map[int]string{}}
}

func (w *processWatch) sample() (int64, error) {
	output, err := psCommand().Output()
	if err != nil {
		return 0, err
	}
	processes := parseProcesses(output)
	w.mu.Lock()
	defer w.mu.Unlock()
	pids, rss, _ := treeOf(processes, w.root, w.seen, w.reaped)
	for _, pid := range pids {
		if _, known := w.seen[pid]; !known {
			w.seen[pid] = processes[pid].started
		}
	}
	return rss, nil
}

func (w *processWatch) run(ctx context.Context, done <-chan struct{}, limitBytes int64, interval time.Duration, exceeded func(int64)) {
	_, _ = w.sample()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			w.killAll()
			return
		case <-done:
			w.exited()
			w.killAll()
			return
		case <-ticker.C:
			rss, err := w.sample()
			if err == nil && limitBytes > 0 && rss > limitBytes {
				exceeded(rss)
			}
		}
	}
}

func (w *processWatch) exited() {
	w.mu.Lock()
	w.reaped = true
	w.mu.Unlock()
}

func (w *processWatch) killAll() {
	output, err := psCommand().Output()
	w.mu.Lock()
	seen := make(map[int]string, len(w.seen))
	for pid, started := range w.seen {
		seen[pid] = started
	}
	reaped := w.reaped
	w.mu.Unlock()
	if err != nil {

		if !reaped {
			killProcessGroup(w.root)
		}
		return
	}
	running := parseProcesses(output)
	pids, _, group := treeOf(running, w.root, seen, reaped)
	for _, pid := range pids {
		killPID(pid)
	}
	if group {
		killGroup(w.root)
	}
}

type processInfo struct {
	ppid, pgid int
	rss        int64
	started    string
}

func parseProcesses(output []byte) map[int]processInfo {
	processes := map[int]processInfo{}
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		kib, err4 := strconv.ParseInt(fields[3], 10, 64)
		if err1 == nil && err2 == nil && err3 == nil && err4 == nil {
			processes[pid] = processInfo{ppid: ppid, pgid: pgid, rss: kib * 1024, started: strings.Join(fields[4:], " ")}
		}
	}
	return processes
}

func treeOf(processes map[int]processInfo, root int, seen map[int]string, reaped bool) ([]int, int64, bool) {
	inTree := map[int]bool{}
	if process, alive := processes[root]; alive {
		started, known := seen[root]
		if (known && process.started == started) || (!known && !reaped) {
			inTree[root] = true
		}
	}
	group := inTree[root]
	for pid, started := range seen {
		if process, alive := processes[pid]; alive && process.started == started {
			inTree[pid] = true
			group = group || process.pgid == root
		}
	}
	for changed := true; changed; {
		changed = false
		for pid, process := range processes {
			if !inTree[pid] && (inTree[process.ppid] || (group && process.pgid == root)) {
				inTree[pid], changed = true, true
			}
		}
	}
	pids := make([]int, 0, len(inTree))
	total := int64(0)
	for pid := range inTree {
		pids = append(pids, pid)
		total += processes[pid].rss
	}
	sort.Ints(pids)
	return pids, total, group
}

func processTree(root int) ([]int, int64, error) {
	output, err := psCommand().Output()
	if err != nil {
		return nil, 0, err
	}
	pids, rss, _ := treeOf(parseProcesses(output), root, nil, false)
	return pids, rss, nil
}

func appendUnique(list []string, values ...string) []string {
	for _, value := range values {
		if value != "" && !contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}
