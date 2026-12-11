package floo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kstenerud/yoloai/internal/config"
	"github.com/kstenerud/yoloai/runtime"
)

// fakeFloo is an httptest stand-in for the Floo sandbox wire API: it
// records each call and answers with the same JSON-line-plus-payload
// framing the real API uses.
type fakeFloo struct {
	calls []string
	auth  string
}

func (f *fakeFloo) handler(w http.ResponseWriter, r *http.Request) {
	call := strings.TrimPrefix(r.URL.Path, "/v1/sandbox/")
	f.calls = append(f.calls, call)
	f.auth = r.Header.Get("Authorization")
	body, _ := io.ReadAll(r.Body)
	head, _, _ := strings.Cut(string(body), "\n")
	var args map[string]any
	_ = json.Unmarshal([]byte(head), &args)

	answer := map[string]any{}
	var payload string
	switch call {
	case "app":
		answer["app_id"] = "app-1"
	case "image":
		answer["built"] = true
	case "create":
		answer["sandbox_id"] = "sb-1"
	case "named":
		answer["sandbox_id"] = "sb-1"
	case "wait":
		answer["exit_code"] = nil
	case "get_tags":
		answer["tags"] = map[string]any{runtime.LabelSandbox: "box"}
	case "run":
		answer["process_id"] = "p-1"
		answer["chunks"] = []any{[]any{1, 6}, []any{2, 4}}
		answer["ended"] = true
		answer["returncode"] = 0
		payload = "hello\nerr\n"
	case "list":
		answer["sandboxes"] = []any{"sb-1"}
	}
	encoded, _ := json.Marshal(answer)
	fmt.Fprintf(w, "%s\n%s", encoded, payload)
}

func newTestRuntime(t *testing.T) (*Runtime, *fakeFloo) {
	t.Helper()
	fake := &fakeFloo{}
	server := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(server.Close)
	layout := config.NewLayout(t.TempDir()).WithEnv(map[string]string{
		"FLOO_KEY": "test-key", "FLOO_API_URL": server.URL,
	})
	return New(layout), fake
}

func TestProbeRequiresKey(t *testing.T) {
	if status, _ := probe(context.Background(), nil); status != runtime.ProbeAbsent {
		t.Fatalf("probe without key = %v, want absent", status)
	}
	if status, _ := probe(context.Background(), map[string]string{"FLOO_KEY": "k"}); status != runtime.ProbeRunning {
		t.Fatalf("probe with key = %v, want running", status)
	}
}

func TestCreateExecRemove(t *testing.T) {
	rt, fake := newTestRuntime(t)
	ctx := context.Background()

	if err := rt.Create(ctx, runtime.InstanceConfig{Name: "box"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if fake.auth != "Bearer test-key" {
		t.Fatalf("auth header = %q", fake.auth)
	}
	result, err := rt.Exec(ctx, "box", []string{"echo", "hello"}, "")
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if result.Stdout != "hello" || result.ExitCode != 0 {
		t.Fatalf("Exec result = %+v", result)
	}
	info, err := rt.Inspect(ctx, "box")
	if err != nil || !info.Running {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
	if err := rt.Remove(ctx, "box"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	want := []string{"app", "image", "create", "run", "wait", "get_tags", "terminate"}
	if strings.Join(fake.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", fake.calls, want)
	}
}

func TestCreateRefusesMounts(t *testing.T) {
	rt, _ := newTestRuntime(t)
	err := rt.Create(context.Background(), runtime.InstanceConfig{
		Name:   "box",
		Mounts: []runtime.MountSpec{{HostPath: "/host", ContainerPath: "/work"}},
	})
	if err == nil || !strings.Contains(err.Error(), "bind mounts") {
		t.Fatalf("Create with mounts err = %v, want bind-mount refusal", err)
	}
}
