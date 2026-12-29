package gpulocktest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func LabelDocker(t testing.TB) (binary, state string) {
	t.Helper()
	dir := t.TempDir()
	state = filepath.Join(dir, "state")
	if err := os.MkdirAll(filepath.Join(state, "containers"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
state='` + state + `'
case "$1" in
--version) echo "Docker version 27.3.1, build ce12230" ;;
ps)
	shift
	filters="" format=""
	while [ $# -gt 0 ]; do
		case "$1" in
		--filter) shift; filters="$filters ${1#label=}" ;;
		--format) shift; format="$1" ;;
		esac
		shift
	done
	for file in "$state"/containers/*; do
		[ -f "$file" ] || continue
		ok=1
		for filter in $filters; do
			case "$filter" in
			*=*) grep -qxF "$filter" "$file" || ok="" ;;
			*) grep -q "^$filter=" "$file" || ok="" ;;
			esac
		done
		[ -n "$ok" ] || continue
		id=$(basename "$file")
		if [ -n "$format" ]; then
			key=$(echo "$format" | sed -n 's/.*{{.Label "\([^"]*\)"}}.*/\1/p')
			value=$(grep "^$key=" "$file" | head -n 1 | cut -d= -f2-)
			echo "$id $value"
		else
			echo "$id"
		fi
	done
	;;
rm)
	shift 2
	for id in "$@"; do
		if [ -f "$state/containers/$id" ]; then
			rm -f "$state/containers/$id"
			echo "$id" >> "$state/removed"
		else
			echo "Error response from daemon: No such container: $id" >&2
		fi
	done
	;;
*) echo "unexpected docker $*" >&2; exit 2 ;;
esac
`
	binary = filepath.Join(dir, "docker")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, state
}

func AddContainer(t testing.TB, state, id string, labels map[string]string) {
	t.Helper()
	var lines []string
	for key, value := range labels {
		lines = append(lines, key+"="+value)
	}
	slices.Sort(lines)
	if err := os.WriteFile(filepath.Join(state, "containers", id), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func Removed(state string) []string {
	data, _ := os.ReadFile(filepath.Join(state, "removed"))
	return strings.Fields(string(data))
}

func Running(state string) []string {
	entries, _ := os.ReadDir(filepath.Join(state, "containers"))
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry.Name())
	}
	slices.Sort(ids)
	return ids
}

func FakeNvidiaSMI(t *testing.T, answers map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n"
	keys := make([]string, 0, len(answers))
	for key := range answers {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		script += "*" + key + "*) cat <<'END'\n" + answers[key] + "\nEND\n;;\n"
	}
	script += "*) exit 9 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}
