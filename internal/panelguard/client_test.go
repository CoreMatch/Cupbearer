package panelguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubClient 把插件调用点指向临时目录里的假解释器与 cli.py，
// 并记录每次 exec 的参数序列。
func stubClient(t *testing.T, handler func(sub string, args []string) (string, error)) (*Client, *[]string) {
	t.Helper()
	dir := t.TempDir()
	py := filepath.Join(dir, "python")
	plugin := filepath.Join(dir, "ha_service_guard")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{py, filepath.Join(plugin, "cli.py")} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	c := NewWithRunner(Options{PythonBin: py, PluginDir: plugin},
		func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			if name != py {
				return nil, nil, fmt.Errorf("unexpected interpreter %q", name)
			}
			// call() 组装为 [cli, --config, <path>, <sub>, flags...]
			sub := ""
			if len(args) > 3 {
				sub = args[3]
			}
			stdout, err := handler(sub, args)
			calls = append(calls, strings.Join(args, " "))
			return []byte(stdout), nil, err
		})
	return c, &calls
}

func TestDefaultsAndFlagOrder(t *testing.T) {
	c, calls := stubClient(t, func(string, []string) (string, error) {
		return `{"status":true,"msg":"ok","data":{"code":"ok"}}`, nil
	})
	if got := c.Opt().StartMode; got != "panel" {
		t.Fatalf("default start mode = %q, want panel", got)
	}
	if got := c.Opt().ConfigPath; got != filepath.Join(c.Opt().PluginDir, "config.json") {
		t.Fatalf("default config path = %q", got)
	}
	if err := c.Available(); err != nil {
		t.Fatalf("Available: %v", err)
	}
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(*calls))
	}
	args := strings.Fields((*calls)[0])
	cli := filepath.Join(c.Opt().PluginDir, "cli.py")
	if args[0] != cli || args[1] != "--config" || args[3] != "ping" {
		t.Fatalf("argument order wrong: %v", args)
	}
}

func TestRestartRequestArgs(t *testing.T) {
	c, calls := stubClient(t, func(string, []string) (string, error) {
		return `{"status":true,"msg":"ok","data":{"code":"ok","new_pid":4242}}`, nil
	})
	env, err := c.Restart(context.Background(), Request{
		Project:        "HRPAuth",
		ExpectedExe:    "/www/wwwroot/hrpauth/current/HRPAuth",
		ExpectedSha256: strings.Repeat("a", 64),
		RequestID:      "run-1/HRPAuth",
		StopTimeout:    15 * time.Second,
		StartTimeout:   30 * time.Second,
		HealthURL:      "http://127.0.0.1:2778/healthz",
		HealthExpect:   204,
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if pid, ok := env.IntField("new_pid"); !ok || pid != 4242 {
		t.Fatalf("new_pid = %v (ok=%v)", env.Data["new_pid"], ok)
	}
	joined := (*calls)[0]
	for _, want := range []string{"restart", "--project HRPAuth", "--expected-exe", "--expected-sha256",
		"--request-id run-1/HRPAuth", "--stop-timeout 15", "--start-timeout 30",
		"--health-url http://127.0.0.1:2778/healthz", "--health-status 204", "--start-mode panel"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q in: %s", want, joined)
		}
	}
}

func TestFailureEnvelopeDecodes(t *testing.T) {
	c, _ := stubClient(t, func(string, []string) (string, error) {
		// 插件的逻辑失败也是非零退出，但 stdout 带可信信封。
		return `{"status":false,"msg":"拒绝重启","data":{"code":"hash_mismatch","actual":"deadbeef"}}`,
			errors.New("exit status 2")
	})
	_, err := c.Restart(context.Background(), Request{Project: "x"})
	var f *Failure
	if !errors.As(err, &f) {
		t.Fatalf("error = %v, want *Failure", err)
	}
	if f.Code != CodeHashMismatch {
		t.Fatalf("code = %q, want %q", f.Code, CodeHashMismatch)
	}
	if !IsCode(err, CodeHashMismatch) {
		t.Fatal("IsCode failed to match hash_mismatch")
	}
	if f.Data["actual"] != "deadbeef" {
		t.Fatalf("detail lost: %v", f.Data)
	}
}

func TestNonJSONOutputIsNotAFailureCode(t *testing.T) {
	c, _ := stubClient(t, func(string, []string) (string, error) {
		return "Traceback (most recent call last): ...", nil
	})
	_, err := c.ListProjects(context.Background())
	if err == nil || strings.Contains(err.Error(), "json:") {
		t.Fatalf("err = %v, want envelope message", err)
	}
	if !strings.Contains(err.Error(), "no JSON envelope") {
		t.Fatalf("err = %v, want 'no JSON envelope'", err)
	}
	var f *Failure
	if errors.As(err, &f) {
		t.Fatal("unparseable output must not masquerade as a plugin failure")
	}
}

func TestMissingPluginIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	c := New(Options{PythonBin: filepath.Join(dir, "nope"), PluginDir: filepath.Join(dir, "nope")})
	if err := c.Available(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Available = %v, want ErrUnavailable", err)
	}
	if _, err := c.Ping(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Ping = %v, want ErrUnavailable", err)
	}
}

func TestLookupAndEnvelopeHelpers(t *testing.T) {
	c, _ := stubClient(t, func(sub string, _ []string) (string, error) {
		if sub != "list-projects" {
			return "", fmt.Errorf("unexpected sub %s", sub)
		}
		return `{"status":true,"msg":"ok","data":{"projects":[
			{"name":"HRPAuth","allowlisted":true,"exe":"/www/wwwroot/hrpauth/current/HRPAuth","port":2778,"status":"running","pid_file":"/var/tmp/gopids/HRPAuth.pid","pid_file_state":"alive"},
			{"name":"Other","allowlisted":false,"exe":"/x","port":0,"status":"stopped","pid_file":"/var/tmp/gopids/Other.pid","pid_file_state":"missing"}]}}`, nil
	})
	list, err := c.ListProjects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "HRPAuth" || !list[0].Allowlisted || list[0].Port != 2778 {
		t.Fatalf("list = %+v", list)
	}
	p, err := c.Lookup(context.Background(), "Missing")
	if err != nil || p != nil {
		t.Fatalf("Lookup missing = %v, %v; want nil, nil", p, err)
	}
	p, err = c.Lookup(context.Background(), "Other")
	if err != nil || p == nil || p.PidFileState != "missing" {
		t.Fatalf("Lookup Other = %+v, %v", p, err)
	}
	var env Envelope
	if err := json.Unmarshal([]byte(`{"status":true,"msg":"","data":{"code":"already_current"}}`), &env); err != nil {
		t.Fatal(err)
	}
	if env.Code() != CodeAlreadyCurrent {
		t.Fatalf("Code = %q", env.Code())
	}
}
