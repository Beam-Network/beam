package seat

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"

	"github.com/Beam-Network/beam/internal/modelserve"
)

func newUploadSeat(t *testing.T, quota int64) (*seatServe, computetest.ServeMediaClient) {
	t.Helper()
	s, client := newBareServeSeat(t)
	s.store = &serveStore{directory: filepath.Join(s.host.directory, "serve-data"), quota: quota}
	return s, client
}

func sha256Hex(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func storeEmpty(t *testing.T, s *seatServe) {
	t.Helper()
	if limit, used := s.store.usage(); used != 0 {
		t.Fatalf("the store holds %d of %d bytes", used, limit)
	}
	entries, _ := os.ReadDir(filepath.Join(s.store.directory, serveUploadDirectory))
	if len(entries) != 0 {
		t.Fatalf("upload files were left: %v", entries)
	}
	all, _ := os.ReadDir(s.store.directory)
	for _, entry := range all {
		if entry.Name() != serveUploadDirectory {
			t.Fatalf("the store holds %s", entry.Name())
		}
	}
}

func storeStatusOf(t *testing.T, client computetest.ServeMediaClient) map[string]any {
	t.Helper()
	status := client.Status(t)
	store, present := status["store"]
	if !present {
		t.Fatalf("the status names no store: %v", status)
	}
	if store == nil {
		return nil
	}
	return store.(map[string]any)
}

func TestServeUploadKeepsAVersionAJobReads(t *testing.T) {
	s, client := newUploadSeat(t, 1<<20)
	if store := storeStatusOf(t, client); store["limitBytes"] != float64(1<<20) || store["usedBytes"] != float64(0) {
		t.Fatalf("status store %v", store)
	}
	video := bytes.Repeat([]byte("frame"), 40_000)
	response := client.Put(t, "in-unitupload", bytes.NewReader(video), int64(len(video)), map[string]string{
		"Content-Type": "video/mp4", "X-Beam-File-Name": "clip%20one.mp4", "X-Beam-Dataset-SHA256": sha256Hex(video)})
	var answer map[string]any
	_ = json.NewDecoder(response.Body).Decode(&answer)
	response.Body.Close()
	if response.StatusCode != http.StatusCreated || answer["dataset"] != "in-unitupload" || answer["version"] != float64(1) ||
		answer["size"] != float64(len(video)) || answer["sha256"] != sha256Hex(video) || answer["mediaType"] != "video/mp4" ||
		answer["name"] != "clip one.mp4" {
		t.Fatalf("upload: %d %v", response.StatusCode, answer)
	}
	if store := storeStatusOf(t, client); store["usedBytes"] != float64(len(video)) {
		t.Fatalf("status store after the upload %v", store)
	}

	file, record, err := s.store.OpenDataset("in-unitupload", 1)
	if err != nil {
		t.Fatal(err)
	}
	read, _ := io.ReadAll(file)
	file.Close()
	if !bytes.Equal(read, video) || record.SizeBytes != int64(len(video)) || record.SHA256 != sha256Hex(video) || record.MediaType != "video/mp4" || record.Confidential {
		t.Fatalf("version 1: %+v (%d bytes)", record, len(read))
	}

	csv := []byte("a,b\n1,2\n")
	response = client.Put(t, "in-unitupload", bytes.NewReader(csv), int64(len(csv)), map[string]string{"Content-Type": "text/csv"})
	answer = nil
	_ = json.NewDecoder(response.Body).Decode(&answer)
	response.Body.Close()
	if response.StatusCode != http.StatusCreated || answer["version"] != float64(2) || answer["name"] != serveUploadDefaultName {
		t.Fatalf("second upload: %d %v", response.StatusCode, answer)
	}
	entries, _ := os.ReadDir(filepath.Join(s.store.directory, serveUploadDirectory))
	if len(entries) != 0 {
		t.Fatalf("upload files were left: %v", entries)
	}

	s.serviceID = "msvc_unitupload01"
	job := client.Op(t, modelserve.OperationJob, map[string]any{"serviceId": "msvc_unitupload01", "jobId": "mjob_unitupload01",
		"operation": "detect-video", "inputs": map[string]any{"video": map[string]any{"kind": "dataset", "dataset": "in-unitupload", "version": 1}},
		"output": map[string]any{"kind": "dataset", "dataset": "out-unitupload"}})
	if last := job.Wait(t, 10*time.Second); job.Status != http.StatusOK || last["type"] != "error" ||
		last["error"].(map[string]any)["code"] != modelserve.CodeNotFound {
		t.Fatalf("job: %d %v", job.Status, last)
	}
}

func TestServeUploadTooLargeIsRefusedFirst(t *testing.T) {
	s, client := newUploadSeat(t, 64<<10)
	large := bytes.Repeat([]byte{7}, 4<<20)
	response := client.Put(t, "in-large", bytes.NewReader(large), int64(len(large)), map[string]string{"Content-Type": "video/mp4"})
	if response.StatusCode != http.StatusRequestEntityTooLarge || readServeError(t, response) != codeServeInputTooLarge {
		t.Fatalf("too large: %d", response.StatusCode)
	}
	storeEmpty(t, s)

	body := &countingReader{reader: bytes.NewReader(large)}
	request := httptest.NewRequest(http.MethodPut, "/datasets/in-large", body)
	request.ContentLength = int64(len(large))
	request.Header.Set("Content-Type", "video/mp4")
	recorder := httptest.NewRecorder()
	s.upload(recorder, request, "in-large")
	if recorder.Code != http.StatusRequestEntityTooLarge || body.read != 0 {
		t.Fatalf("too large in process: %d, %d bytes read", recorder.Code, body.read)
	}
	storeEmpty(t, s)

	first := bytes.Repeat([]byte{1}, 40<<10)
	if response := client.Put(t, "in-fill", bytes.NewReader(first), int64(len(first)), map[string]string{"Content-Type": "text/csv"}); response.StatusCode != http.StatusCreated {
		t.Fatalf("fill: %d", response.StatusCode)
	}
	second := bytes.Repeat([]byte{2}, 30<<10)
	if response := client.Put(t, "in-fill", bytes.NewReader(second), int64(len(second)), map[string]string{"Content-Type": "text/csv"}); response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the free bytes: %d", response.StatusCode)
	}

	s.store.quota = 0
	if response := client.Put(t, "in-small", bytes.NewReader([]byte("x")), 1, map[string]string{"Content-Type": "text/plain"}); response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("no reservation: %d", response.StatusCode)
	}
}

type countingReader struct {
	reader io.Reader
	read   int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += n
	return n, err
}

func TestServeUploadKeepsNothingFromABadBody(t *testing.T) {
	s, client := newUploadSeat(t, 1<<20)
	data := []byte("public,data\n1,2\n")
	response := client.Put(t, "in-bad", bytes.NewReader(data), int64(len(data)), map[string]string{
		"Content-Type": "text/csv", "X-Beam-Dataset-SHA256": sha256Hex([]byte("other"))})
	if response.StatusCode != http.StatusUnprocessableEntity || readServeError(t, response) != codeServeInputCorrupt {
		t.Fatalf("sha mismatch: %d", response.StatusCode)
	}
	storeEmpty(t, s)

	for _, test := range []struct {
		name string
		body []byte
		size int64
	}{
		{"short", data[:5], int64(len(data))},
		{"long", append(append([]byte{}, data...), data...), int64(len(data))},
	} {
		request := httptest.NewRequest(http.MethodPut, "/datasets/in-bad", bytes.NewReader(test.body))
		request.ContentLength = test.size
		request.Header.Set("Content-Type", "text/csv")
		recorder := httptest.NewRecorder()
		s.upload(recorder, request, "in-bad")
		if recorder.Code != http.StatusUnprocessableEntity || !bytes.Contains(recorder.Body.Bytes(), []byte(codeServeInputCorrupt)) {
			t.Fatalf("%s body: %d %s", test.name, recorder.Code, recorder.Body)
		}
		storeEmpty(t, s)
	}

	cut, _ := http.NewRequest(http.MethodPut, client.URL("/datasets/in-bad"), io.MultiReader(bytes.NewReader(data[:5]), errorReader{}))
	cut.ContentLength = int64(len(data))
	cut.Header.Set("Authorization", "Bearer "+client.Ticket)
	cut.Header.Set("Content-Type", "text/csv")
	if response, err := client.HTTPClient().Do(cut); err == nil {
		response.Body.Close()
		if response.StatusCode == http.StatusCreated {
			t.Fatal("a cut body was kept")
		}
	}

	time.Sleep(300 * time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, reserved := s.store.usage(); reserved == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("an upload's reservation was kept")
		}
		time.Sleep(20 * time.Millisecond)
	}
	storeEmpty(t, s)
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestServeUploadRefusesBadRequests(t *testing.T) {
	s, client := newUploadSeat(t, 1<<20)
	data := []byte("x")
	for _, test := range []struct {
		name    string
		dataset string
		headers map[string]string
		status  int
	}{
		{"dataset", ".hidden", map[string]string{"Content-Type": "text/plain"}, http.StatusBadRequest},
		{"file name", "in-ok", map[string]string{"Content-Type": "text/plain", "X-Beam-File-Name": "a%2Fb"}, http.StatusBadRequest},
		{"file name dots", "in-ok", map[string]string{"Content-Type": "text/plain", "X-Beam-File-Name": ".."}, http.StatusBadRequest},
		{"file name control", "in-ok", map[string]string{"Content-Type": "text/plain", "X-Beam-File-Name": "a%0Ab"}, http.StatusBadRequest},
		{"media type", "in-ok", map[string]string{"Content-Type": "text/plain; charset=utf-8"}, http.StatusBadRequest},
		{"no media type", "in-ok", map[string]string{}, http.StatusBadRequest},
		{"digest", "in-ok", map[string]string{"Content-Type": "text/plain", "X-Beam-Dataset-SHA256": "ABC"}, http.StatusBadRequest},
	} {
		response := client.Put(t, test.dataset, bytes.NewReader(data), 1, test.headers)
		if response.StatusCode != test.status || readServeError(t, response) != modelserve.CodeInputInvalid {
			t.Fatalf("%s: %d", test.name, response.StatusCode)
		}
	}
	request := httptest.NewRequest(http.MethodPut, "/datasets/in-ok", bytes.NewReader(data))
	request.ContentLength = -1
	request.Header.Set("Content-Type", "text/plain")
	recorder := httptest.NewRecorder()
	s.upload(recorder, request, "in-ok")
	if recorder.Code != http.StatusLengthRequired {
		t.Fatalf("no Content-Length: %d", recorder.Code)
	}

	unauthorized := client
	unauthorized.Ticket = "not-the-ticket"
	if response := unauthorized.Put(t, "in-ok", bytes.NewReader(data), 1, map[string]string{"Content-Type": "text/plain"}); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong ticket: %d", response.StatusCode)
	}
	storeEmpty(t, s)
}

func TestServeUploadOnAHead(t *testing.T) {
	s, client := newUploadSeat(t, 1<<20)
	s.head = true
	response := client.Put(t, "in-head", bytes.NewReader([]byte("x")), 1, map[string]string{"Content-Type": "text/plain"})
	if response.StatusCode != http.StatusNotFound || readServeError(t, response) != modelserve.CodeNotFound {
		t.Fatalf("head upload: %d", response.StatusCode)
	}
	if store := storeStatusOf(t, client); store != nil {
		t.Fatalf("head status store %v", store)
	}
	if refusal := s.jobInputsRefusal([]byte(`{"inputs":{"f":{"kind":"dataset","dataset":"d","version":1}}}`)); refusal == nil {
		t.Fatal("a head took a dataset input")
	}
}

func TestServeJobInputs(t *testing.T) {
	s := &seatServe{}
	for _, test := range []struct {
		inputs string
		code   string
	}{
		{`{"f":{"kind":"inline","mediaType":"text/csv","data":"YQ=="}}`, ""},
		{`{"f":{"kind":"dataset","dataset":"in-a","version":2}}`, ""},
		{`{"f":{"kind":"dataset","dataset":"in-a","version":2,"path":"a/b.csv"}}`, ""},
		{`{"f":{"kind":"dataset","dataset":"in-a"}}`, modelserve.CodeInputInvalid},
		{`{"f":{"kind":"folder","folder":"data","path":"a.csv"}}`, modelserve.CodeForbidden},
		{`{"f":{"kind":"object","object":"obj_1"}}`, modelserve.CodeForbidden},
		{`{"f":{"kind":"inline","mediaType":"text/csv","data":"YQ=="},"g":{"kind":"store"}}`, modelserve.CodeForbidden},
	} {
		refusal := s.jobInputsRefusal([]byte(`{"serviceId":"msvc_x","inputs":` + test.inputs + `}`))
		code := ""
		if refusal != nil {
			code = refusal.Code
		}
		if code != test.code {
			t.Fatalf("%s: %q, want %q (%v)", test.inputs, code, test.code, refusal)
		}
	}
}

func TestServeStoreCountsUploadsInProgress(t *testing.T) {
	store := &serveStore{directory: t.TempDir(), quota: 100}
	release, _, ok := store.reserve(80)
	if !ok {
		t.Fatal("80 of 100 bytes refused")
	}
	if _, _, ok := store.reserve(30); ok {
		t.Fatal("110 of 100 bytes reserved")
	}
	output := filepath.Join(t.TempDir(), "out")
	_ = os.WriteFile(output, bytes.Repeat([]byte{1}, 30), 0o600)
	if _, err := store.KeepDataset(t.Context(), output, modelserve.DatasetVersion{Dataset: "out", SizeBytes: 30,
		SHA256: sha256Hex(bytes.Repeat([]byte{1}, 30)), MediaType: "text/plain"}, "", ""); err != modelserve.ErrStoreFull {
		t.Fatalf("a job output past the reservations: %v", err)
	}
	release()
	release()
	if limit, used := store.usage(); limit != 100 || used != 0 {
		t.Fatalf("usage %d/%d", used, limit)
	}
}

type failingDisk struct {
	writer io.Writer
	left   int
}

func (d *failingDisk) Write(p []byte) (int, error) {
	if len(p) > d.left {
		n, _ := d.writer.Write(p[:d.left])
		d.left = 0
		return n, errors.New("no space left on device")
	}
	d.left -= len(p)
	return d.writer.Write(p)
}

func TestServeUploadDiskErrorIsTheSeats(t *testing.T) {
	s, client := newUploadSeat(t, 1<<20)
	s.store.wrapUploadWriter = func(writer io.Writer) io.Writer { return &failingDisk{writer: writer, left: 1000} }
	data := bytes.Repeat([]byte{9}, 64<<10)
	for _, through := range []string{"in process", "through the mount"} {
		var status int
		var body []byte
		if through == "in process" {
			request := httptest.NewRequest(http.MethodPut, "/datasets/in-disk", bytes.NewReader(data))
			request.ContentLength = int64(len(data))
			request.Header.Set("Content-Type", "video/mp4")
			recorder := httptest.NewRecorder()
			s.upload(recorder, request, "in-disk")
			status, body = recorder.Code, recorder.Body.Bytes()
		} else {
			response := client.Put(t, "in-disk", bytes.NewReader(data), int64(len(data)), map[string]string{"Content-Type": "video/mp4"})
			body, _ = io.ReadAll(response.Body)
			response.Body.Close()
			status = response.StatusCode
		}
		var answer struct {
			Error struct {
				Code      string `json:"code"`
				Retryable bool   `json:"retryable"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &answer)
		if status != http.StatusInternalServerError || answer.Error.Code != modelserve.CodeProgramFailed || !answer.Error.Retryable {
			t.Fatalf("%s: %d %s", through, status, body)
		}
		storeEmpty(t, s)
	}
}

func TestServeStoreOrphanVersionFileNeverBlocksWrites(t *testing.T) {
	s, client := newUploadSeat(t, 1<<20)
	first := []byte("a,b\n1,2\n")
	put := func(data []byte) map[string]any {
		t.Helper()
		response := client.Put(t, "in-orphan", bytes.NewReader(data), int64(len(data)), map[string]string{"Content-Type": "text/csv"})
		var answer map[string]any
		_ = json.NewDecoder(response.Body).Decode(&answer)
		response.Body.Close()
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("upload: %d %v", response.StatusCode, answer)
		}
		return answer
	}
	if answer := put(first); answer["version"] != float64(1) {
		t.Fatalf("first upload %v", answer)
	}

	orphan := s.store.versionPath("in-orphan", 2)
	if err := os.WriteFile(orphan, bytes.Repeat([]byte{7}, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan+".json.tmp", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if store := storeStatusOf(t, client); store["usedBytes"] != float64(len(first)) {
		t.Fatalf("the orphan counts: %v", store)
	}
	second := []byte("c,d\n3,4\n")
	if answer := put(second); answer["version"] != float64(2) {
		t.Fatalf("the upload after an orphan %v", answer)
	}
	file, record, err := s.store.OpenDataset("in-orphan", 2)
	if err != nil {
		t.Fatal(err)
	}
	read, _ := io.ReadAll(file)
	file.Close()
	if !bytes.Equal(read, second) || record.SHA256 != sha256Hex(second) {
		t.Fatalf("version 2 is not the new upload: %q %+v", read, record)
	}
	if _, err := os.Stat(orphan + ".json.tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the orphan's temporary record stays: %v", err)
	}

	stuck := s.store.versionPath("in-orphan", 3)
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "part"), bytes.Repeat([]byte{8}, 3000), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, used := s.store.usage(); used != int64(len(first)+len(second)) {
		t.Fatalf("usage counts the orphan: %d", used)
	}
	output := filepath.Join(t.TempDir(), "out")
	content := []byte("label\ncat\n")
	_ = os.WriteFile(output, content, 0o600)
	kept, err := s.store.KeepDataset(t.Context(), output, modelserve.DatasetVersion{Dataset: "in-orphan", SizeBytes: int64(len(content)),
		SHA256: sha256Hex(content), MediaType: "text/csv"}, "", "")
	if err != nil || kept.Version != 4 {
		t.Fatalf("the job output after an orphan: %+v %v", kept, err)
	}
	if file, _, err := s.store.OpenDataset("in-orphan", 0); err != nil {
		t.Fatal(err)
	} else {
		read, _ = io.ReadAll(file)
		file.Close()
		if !bytes.Equal(read, content) {
			t.Fatalf("the latest version is %q", read)
		}
	}
}
