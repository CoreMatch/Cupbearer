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

// stubSiteClient 把站点调用点指向临时目录里的假解释器/cli.py/config.json，
// 并记录每次 exec 的 argv 与 stdin。
func stubSiteClient(t *testing.T, secret string, handler func(op string, args []string, stdin []byte) (string, error)) (*SiteClient, *[][]byte) {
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
	cfg, _ := json.Marshal(map[string]any{"secret": secret})
	if err := os.WriteFile(filepath.Join(plugin, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdins [][]byte
	c := NewSiteClientWithRunner(Options{PythonBin: py, PluginDir: plugin},
		func(_ context.Context, name string, args []string, stdin []byte) ([]byte, []byte, error) {
			if name != py {
				return nil, nil, fmt.Errorf("unexpected interpreter %q", name)
			}
			// call() 组装为 [cli, --config, <path>, site, --op, <op>]
			op := ""
			if len(args) >= 6 {
				op = args[5]
			}
			stdins = append(stdins, stdin)
			stdout, err := handler(op, args, stdin)
			return []byte(stdout), nil, err
		})
	return c, &stdins
}

// 金样本：与插件 core/site_ops.py 的 canonical_payload/sign_request 逐字节对齐
// （期望值由 Python json.dumps(sort_keys=True, separators=(",",":"), ensure_ascii=False)
// 与 hmac-sha256 独立生成）。
func goldenSiteBody() map[string]any {
	return map[string]any{
		"site_id": "docs", "domain": "docs.example.com", "root": "/www/wwwroot/docs",
		"producer_bound": false, "execution_id": "exec-1", "step_id": "step-1",
		"nested": map[string]any{"z": 1, "a": "<x>&中"},
	}
}

func TestSiteCanonicalJSONMatchesPlugin(t *testing.T) {
	got, err := canonicalSiteJSON(goldenSiteBody())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"domain":"docs.example.com","execution_id":"exec-1","nested":{"a":"<x>&中","z":1},"producer_bound":false,"root":"/www/wwwroot/docs","site_id":"docs","step_id":"step-1"}`
	if string(got) != want {
		t.Fatalf("canonical mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestSiteSignRequestGolden(t *testing.T) {
	sig, err := signSiteRequest("test-secret", "site-create", 1700000000, "abcdef0123456789", goldenSiteBody())
	if err != nil {
		t.Fatal(err)
	}
	want := "5890a5eb4d9769597044e79e9c2b380dd6d578fb3cc2aa29b3c6a9eaa3c291fa"
	if sig != want {
		t.Fatalf("signature = %s, want %s", sig, want)
	}
}

func TestSiteCreateWireFormat(t *testing.T) {
	c, stdins := stubSiteClient(t, "test-secret", func(op string, args []string, _ []byte) (string, error) {
		if op != "site-create" {
			return "", fmt.Errorf("op = %q", op)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, " site --op site-create") {
			return "", fmt.Errorf("argv missing site subcommand: %v", args)
		}
		return `{"status":true,"msg":"ok","data":{"code":"ok","action":"created","panel_id":7,"panel_name":"docs","root":"/www/wwwroot/docs","domains":["docs.example.com"]}}`, nil
	})
	env, err := c.Create(context.Background(), "docs", "docs.example.com", "/www/wwwroot/docs", false, "exec-1", "step-1")
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := env.IntField("panel_id"); !ok || id != 7 {
		t.Fatalf("panel_id = %v (ok=%v)", env.Data["panel_id"], ok)
	}
	if len(*stdins) != 1 {
		t.Fatalf("stdin calls = %d, want 1", len(*stdins))
	}
	var payload map[string]any
	if err := json.Unmarshal((*stdins)[0], &payload); err != nil {
		t.Fatal(err)
	}
	ts, ok := payload["ts"].(float64)
	if !ok || time.Now().Unix()-int64(ts) > 60 {
		t.Fatalf("ts = %v, want current unix seconds", payload["ts"])
	}
	nonce, _ := payload["nonce"].(string)
	if len(nonce) < 8 || len(nonce) > 128 {
		t.Fatalf("nonce = %q, want 8..128 chars", nonce)
	}
	sig, _ := payload["signature"].(string)
	body := map[string]any{}
	for k, v := range payload {
		if k == "ts" || k == "nonce" || k == "signature" {
			continue
		}
		body[k] = v
	}
	want, err := signSiteRequest("test-secret", "site-create", int64(ts), nonce, body)
	if err != nil {
		t.Fatal(err)
	}
	if sig != want {
		t.Fatalf("signature over transmitted payload mismatch: %s != %s", sig, want)
	}
	if body["execution_id"] != "exec-1" || body["step_id"] != "step-1" || body["producer_bound"] != false {
		t.Fatalf("mutation fields wrong: %v", body)
	}
}

func TestSiteFailureEnvelopeDecodes(t *testing.T) {
	c, _ := stubSiteClient(t, "test-secret", func(string, []string, []byte) (string, error) {
		return `{"status":false,"msg":"探针失败","data":{"code":"site_verify_failed","ok":false}}`,
			errors.New("exit status 2")
	})
	_, err := c.Verify(context.Background(), "docs", []SiteVerifyCheck{{Domain: "docs.example.com", Path: "/", ExpectStatus: 200}})
	var f *Failure
	if !errors.As(err, &f) {
		t.Fatalf("error = %v, want *Failure", err)
	}
	if f.Code != CodeSiteVerifyFailed || !IsCode(err, CodeSiteVerifyFailed) {
		t.Fatalf("code = %q, want site_verify_failed", f.Code)
	}
}

func TestSiteCertificatePEMOnlyViaStdin(t *testing.T) {
	pem := "-----BEGIN CERTIFICATE-----\nSECRET-MATERIAL\n-----END CERTIFICATE-----"
	c, stdins := stubSiteClient(t, "test-secret", func(_ string, args []string, stdin []byte) (string, error) {
		if strings.Contains(strings.Join(args, " "), "SECRET-MATERIAL") {
			return "", errors.New("PEM leaked into argv")
		}
		if !strings.Contains(string(stdin), "SECRET-MATERIAL") {
			return "", errors.New("PEM missing from stdin")
		}
		return `{"status":true,"msg":"ok","data":{"code":"ok","action":"installed"}}`, nil
	})
	if _, err := c.Certificate(context.Background(), "docs", pem, "key", true, nil, "exec-1", "step-1"); err != nil {
		t.Fatal(err)
	}
	if len(*stdins) != 1 {
		t.Fatalf("stdin calls = %d", len(*stdins))
	}
}

func TestSitePayloadLimit(t *testing.T) {
	c, stdins := stubSiteClient(t, "test-secret", func(string, []string, []byte) (string, error) {
		return "", errors.New("must not be called")
	})
	huge := strings.Repeat("x", 2<<20)
	_, err := c.Certificate(context.Background(), "docs", huge, "key", false, nil, "exec-1", "step-1")
	if err == nil || !strings.Contains(err.Error(), "stdin limit") {
		t.Fatalf("error = %v, want stdin limit rejection", err)
	}
	if len(*stdins) != 0 {
		t.Fatal("oversized payload must be rejected before exec")
	}
}

func TestSiteSecretMissing(t *testing.T) {
	c, _ := stubSiteClient(t, "", func(string, []string, []byte) (string, error) {
		return "", errors.New("must not be called")
	})
	_, err := c.Inspect(context.Background(), "docs")
	if err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("error = %v, want missing-secret rejection", err)
	}
}

func TestSiteCapabilitiesViaPing(t *testing.T) {
	c, _ := stubSiteClient(t, "test-secret", func(op string, args []string, _ []byte) (string, error) {
		if len(args) < 4 || args[3] != "ping" {
			return "", fmt.Errorf("capabilities must go through ping, got %v (op=%q)", args, op)
		}
		return `{"status":true,"msg":"ok","data":{"site_capabilities":{"schema_version":1,"server":"apache","apache_version":"2.4.62","panel_build":"9.0.0","plugin_revision":"1.4.0","actions":{"site-inspect":{"enabled":true,"reason":""},"site-create":{"enabled":false,"reason":"action_unproven"}}}}}`, nil
	})
	caps, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Server != "apache" || caps.SchemaVersion != 1 {
		t.Fatalf("caps = %+v", caps)
	}
	if !caps.Enabled("site-inspect") || caps.Enabled("site-create") || caps.Enabled("site-unknown") {
		t.Fatalf("enabled gating wrong: %+v", caps.Actions)
	}
}

func TestSiteCapabilitiesAbsent(t *testing.T) {
	c, _ := stubSiteClient(t, "test-secret", func(string, []string, []byte) (string, error) {
		return `{"status":true,"msg":"ok","data":{}}`, nil
	})
	if _, err := c.Capabilities(context.Background()); err == nil {
		t.Fatal("missing site_capabilities must be an explicit error")
	}
}