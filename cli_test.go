package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestRunCLIOutputChecks(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.json")
	os.WriteFile(cfg, []byte(`{"endpoint":{"type":"url","url":"http://127.0.0.1:1"}}`), 0o644)
	if c := runCLI(cfg, filepath.Join(dir, "yok", "run.json"), ""); c != 2 {
		t.Fatalf("yazılamayan -o: çıkış %d, 2 bekleniyordu", c)
	}
	if c := runCLI(cfg, filepath.Join(dir, "run.json"), filepath.Join(dir, "yok", "r.html")); c != 2 {
		t.Fatalf("yazılamayan -html: çıkış %d, 2 bekleniyordu", c)
	}
	if c := runCLI("", "", ""); c != 2 {
		t.Fatalf("-f yok: çıkış %d, 2 bekleniyordu", c)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".ibench-*")); len(left) > 0 {
		t.Fatalf("deneme dosyası kaldı: %v", left)
	}
}

func TestSaveRunFailureWarns(t *testing.T) {
	var last error
	r := &Run{Warnings: []string{}}
	save := saveRunTo(filepath.Join(t.TempDir(), "yok", "run.json"), &last)
	save(r)
	save(r)
	if last == nil || len(r.Warnings) != 1 {
		t.Fatalf("err=%v warnings=%v", last, r.Warnings)
	}
}

func TestCompareWithoutIDs(t *testing.T) {
	s, err := newServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"/api/compare", "/api/compare?ids=", "/api/compare?ids=,"} {
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+u, nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d, 400 bekleniyordu", u, w.Code)
		}
	}
}

func TestReportOutputFile(t *testing.T) {
	dir := writeFiles(t, map[string]string{"a.json": `{"name":"a","config":{"slo":{"ttft_ms":1,"tpot_ms":1},"load":{"mode":"concurrency"}},"stages":[]}`})
	out := filepath.Join(dir, "r.html")
	if c := reportCLI("", false, out, []string{filepath.Join(dir, "a.json")}); c != 0 {
		t.Fatalf("çıkış %d", c)
	}
	if b, err := os.ReadFile(out); err != nil || len(b) == 0 {
		t.Fatalf("rapor yazılmadı: %v", err)
	}
	if c := reportCLI("", false, filepath.Join(dir, "yok", "r.html"), []string{filepath.Join(dir, "a.json")}); c != 1 {
		t.Fatalf("çıkış %d, 1 bekleniyordu", c)
	}
}

// -o /dev/null as root: the rename of the atomic save must not replace the device with a file.
func TestSaveRunToPipe(t *testing.T) {
	pipe, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	defer w.Close()
	path := fmt.Sprintf("/proc/self/fd/%d", w.Fd())
	if _, err := os.Stat(path); err != nil {
		t.Skip("no /proc")
	}
	if err := checkWritable(path); err != nil {
		t.Fatal(err)
	}
	var saveErr error
	saveRunTo(path, &saveErr)(&Run{ID: "x"})
	if saveErr != nil {
		t.Fatal(saveErr) // before the read: an empty pipe would block
	}
	b := make([]byte, 1)
	if n, _ := pipe.Read(b); n != 1 || b[0] != '{' {
		t.Fatal("the run must go into the pipe:", string(b))
	}
	if checkWritable(t.TempDir()) == nil {
		t.Error("a directory is not an output file")
	}
}
