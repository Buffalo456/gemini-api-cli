// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package contract_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAgentStatusWaitAndText(t *testing.T) {
	t.Run("wait polls until completed and --text prints bare text", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch n {
			case 1:
				fmt.Fprint(w, `{"id":"int-wait-1","status":"queued"}`)
			case 2:
				fmt.Fprint(w, `{"id":"int-wait-1","status":"in_progress"}`)
			default:
				fmt.Fprint(w, completedInteraction("Final research summary.", `{"total_tokens":42}`))
			}
		}))
		defer server.Close()

		args := append(plainArgs(server.URL), "agent", "status", "int-wait-1", "--wait", "--poll-interval", "10ms", "--text")
		res := runCLI(t, t.TempDir(), nil, args...)
		if res.err != nil {
			t.Fatalf("agent status --wait --text failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if got := strings.TrimSpace(res.stdout); got != "Final research summary." {
			t.Errorf("stdout = %q, want %q", got, "Final research summary.")
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("poll hits = %d, want 3", got)
		}
	})

	t.Run("wait without --text returns completed interaction JSON", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				fmt.Fprint(w, `{"id":"int-wait-2","status":"in_progress"}`)
				return
			}
			fmt.Fprint(w, completedInteraction("Done!", ""))
		}))
		defer server.Close()

		args := append(baseArgs(server.URL), "agent", "status", "int-wait-2", "--wait", "--poll-interval", "10ms")
		res := runCLI(t, t.TempDir(), nil, args...)
		if res.err != nil {
			t.Fatalf("agent status --wait failed: %v\nstderr: %s", res.err, res.stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(res.stdout), &parsed); err != nil {
			t.Fatalf("stdout is not JSON: %v\nstdout: %s", err, res.stdout)
		}
		if parsed["status"] != "completed" {
			t.Errorf("status = %#v, want completed", parsed["status"])
		}
		if calls.Load() != 2 {
			t.Errorf("poll hits = %d, want 2", calls.Load())
		}
	})

	t.Run("--text with -o json returns structured envelope", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, completedInteraction("Structured reply", ""))
		}))
		defer server.Close()

		args := append(baseArgs(server.URL), "agent", "status", "int-1", "--text")
		res := runCLI(t, t.TempDir(), nil, args...)
		if res.err != nil {
			t.Fatalf("agent status --text -o json failed: %v\nstderr: %s", res.err, res.stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(res.stdout), &parsed); err != nil {
			t.Fatalf("stdout is not JSON: %v\nstdout: %s", err, res.stdout)
		}
		if parsed["text"] != "Structured reply" || parsed["status"] != "completed" {
			t.Errorf("unexpected envelope: %#v", parsed)
		}
	})

	t.Run("--wait times out cleanly", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"int-slow","status":"in_progress"}`)
		}))
		defer server.Close()

		args := append(plainArgs(server.URL), "agent", "status", "int-slow", "--wait", "--poll-interval", "15ms", "--wait-timeout", "50ms")
		res := runCLI(t, t.TempDir(), nil, args...)
		if got := exitCode(t, res); got != 1 {
			t.Fatalf("exitCode = %d, want 1\nstderr: %s", got, res.stderr)
		}
		if !strings.Contains(res.stderr, "timed out") {
			t.Errorf("stderr = %q, want timeout message", res.stderr)
		}
	})

	t.Run("validation errors and dry-run", func(t *testing.T) {
		badCases := [][]string{
			{"agent", "status", "int-1", "--wait", "--stream"},
			{"agent", "status", "int-1", "--text", "--stream"},
			{"agent", "status", "int-1", "--wait-timeout", "5s"},
			{"agent", "status", "int-1", "--wait", "--poll-interval", "0s"},
		}
		for _, tc := range badCases {
			res := runCLI(t, t.TempDir(), nil, tc...)
			if got := exitCode(t, res); got != 2 {
				t.Errorf("%v: exitCode = %d, want 2\nstderr: %s", tc, got, res.stderr)
			}
		}

		res := runCLI(t, t.TempDir(), nil, "--no-interactive", "--dry-run", "-o", "json", "agent", "status", "int-dry", "--wait", "--text")
		if res.err != nil {
			t.Fatalf("dry-run failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		if len(previews) != 1 {
			t.Fatalf("dry-run previews = %d, want 1", len(previews))
		}
	})
}

func TestGenerateFirstClassFlags(t *testing.T) {
	t.Run("all flags serialize into expected request JSON", func(t *testing.T) {
		dir := t.TempDir()
		schemaPath := filepath.Join(dir, "schema.json")
		if err := os.WriteFile(schemaPath, []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`), 0o644); err != nil {
			t.Fatal(err)
		}

		args := intentDryRunArgs("generate", "Check build status",
			"--thinking-level", "high",
			"--search",
			"--code-execution",
			"--url-context",
			"--prompt-cache-key", "ci-build-v1",
			"--max-output-tokens", "512",
			"--response-schema", "@"+schemaPath,
			"--stream=false",
		)
		res := runCLI(t, dir, nil, args...)
		if res.err != nil {
			t.Fatalf("generate dry-run failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		if len(previews) != 1 {
			t.Fatalf("previews = %d, want 1", len(previews))
		}
		req := previews[0]["request"].(map[string]any)
		body := req["body"].(map[string]any)

		if body["prompt_cache_key"] != "ci-build-v1" {
			t.Errorf("prompt_cache_key = %#v, want ci-build-v1", body["prompt_cache_key"])
		}
		genCfg, ok := body["generation_config"].(map[string]any)
		if !ok {
			t.Fatalf("missing generation_config: %#v", body)
		}
		if genCfg["thinking_level"] != "high" {
			t.Errorf("thinking_level = %#v, want high", genCfg["thinking_level"])
		}
		if genCfg["max_output_tokens"] != float64(512) {
			t.Errorf("max_output_tokens = %#v, want 512", genCfg["max_output_tokens"])
		}
		tools, ok := body["tools"].([]any)
		if !ok || len(tools) != 3 {
			t.Fatalf("tools = %#v, want 3 tools", body["tools"])
		}
		rf, ok := body["response_format"].(map[string]any)
		if !ok || rf["mime_type"] != "application/json" || rf["type"] != "text" {
			t.Fatalf("response_format = %#v", body["response_format"])
		}
	})

	t.Run("merges with --stdin and --body and rejects duplicates", func(t *testing.T) {
		res := runCLIWithStdin(t, t.TempDir(), nil, "Log output here\n",
			intentDryRunArgs("generate", "--stdin", "Summarize", "--search", "--body", `{"store":false}`)...)
		if res.err != nil {
			t.Fatalf("generate --stdin --search --body failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		body := previews[0]["request"].(map[string]any)["body"].(map[string]any)
		if body["store"] != false {
			t.Errorf("store = %#v, want false", body["store"])
		}
		if _, ok := body["tools"]; !ok {
			t.Errorf("expected tools in merged body: %#v", body)
		}

		dupCases := [][]string{
			{"generate", "hi", "--prompt-cache-key", "k", "--body", `{"prompt_cache_key":"k2"}`},
			{"generate", "hi", "--thinking-level", "low", "--body", `{"generation_config":{"thinking_level":"high"}}`},
			{"generate", "hi", "--thinking-level", "bogus"},
			{"generate", "hi", "--max-output-tokens", "0"},
			{"generate", "hi", "--prompt-cache-key", strings.Repeat("a", 65)},
		}
		for _, tc := range dupCases {
			r := runCLI(t, t.TempDir(), nil, intentDryRunArgs(tc...)...)
			if got := exitCode(t, r); got != 2 {
				t.Errorf("%v: exitCode = %d, want 2\nstderr: %s", tc, got, r.stderr)
			}
		}
	})
}

func TestAgentRunFirstClassFlags(t *testing.T) {
	t.Run("agent variant with --environment remote", func(t *testing.T) {
		res := runCLI(t, t.TempDir(), nil, intentDryRunArgs(
			"agent", "run", "Run pytest",
			"--agent", "antigravity-preview-09-2026",
			"--environment", "remote",
		)...)
		if res.err != nil {
			t.Fatalf("agent run --environment failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		body := previews[0]["request"].(map[string]any)["body"].(map[string]any)
		if body["agent"] != "antigravity-preview-09-2026" {
			t.Errorf("agent = %#v", body["agent"])
		}
		if body["environment"] != "remote" {
			t.Errorf("environment = %#v, want remote", body["environment"])
		}
	})

	t.Run("model variant with --system", func(t *testing.T) {
		res := runCLI(t, t.TempDir(), nil, intentDryRunArgs(
			"agent", "run", "Hello",
			"--model", "gemini-4-neon",
			"--system", "Answer concisely.",
		)...)
		if res.err != nil {
			t.Fatalf("agent run --system failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		body := previews[0]["request"].(map[string]any)["body"].(map[string]any)
		if body["system_instruction"] != "Answer concisely." {
			t.Errorf("system_instruction = %#v", body["system_instruction"])
		}
	})

	t.Run("--system rejected with --agent", func(t *testing.T) {
		res := runCLI(t, t.TempDir(), nil, intentDryRunArgs(
			"agent", "run", "Hi",
			"--agent", "deep-research-preview-04-2026",
			"--system", "Be brief",
		)...)
		if got := exitCode(t, res); got != 2 {
			t.Fatalf("exitCode = %d, want 2\nstderr: %s", got, res.stderr)
		}
	})
}

func TestFilesDownload(t *testing.T) {
	t.Run("downloads file bytes to directory and prints path", func(t *testing.T) {
		var gotPath, gotQuery string
		payload := []byte("generated-binary-bytes-12345")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Disposition", `attachment; filename="clip.mp4"`)
			_, _ = w.Write(payload)
		}))
		defer server.Close()

		outDir := filepath.Join(t.TempDir(), "out")
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}

		args := append(plainArgs(server.URL), "files", "download", "files/vid123", "--out", outDir)
		res := runCLI(t, t.TempDir(), nil, args...)
		if res.err != nil {
			t.Fatalf("files download failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if gotPath != "/download/v1beta/files/vid123:download" || gotQuery != "alt=media" {
			t.Errorf("request = %s?%s, want /download/v1beta/files/vid123:download?alt=media", gotPath, gotQuery)
		}
		wantFile := filepath.Join(outDir, "clip.mp4")
		if strings.TrimSpace(res.stdout) != wantFile {
			t.Errorf("stdout = %q, want %q", strings.TrimSpace(res.stdout), wantFile)
		}
		data, err := os.ReadFile(wantFile)
		if err != nil || string(data) != string(payload) {
			t.Fatalf("downloaded file = %q (err=%v), want %q", string(data), err, string(payload))
		}
	})

	t.Run("supports --out - stdout streaming and JSON envelope", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "hello-stream")
		}))
		defer server.Close()

		res := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "files", "download", "abc123", "--out", "-")...)
		if res.err != nil {
			t.Fatalf("files download --out - failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if res.stdout != "hello-stream" {
			t.Errorf("stdout = %q, want hello-stream", res.stdout)
		}

		// --out - with -o json must be rejected.
		bad := runCLI(t, t.TempDir(), nil, append(baseArgs(server.URL), "files", "download", "abc123", "--out", "-")...)
		if got := exitCode(t, bad); got != 2 {
			t.Errorf("--out - -o json exitCode = %d, want 2", got)
		}

		outFile := filepath.Join(t.TempDir(), "saved.txt")
		jsonRes := runCLI(t, t.TempDir(), nil, append(baseArgs(server.URL), "files", "download", "abc123", "--out", outFile)...)
		if jsonRes.err != nil {
			t.Fatalf("files download -o json failed: %v\nstderr: %s", jsonRes.err, jsonRes.stderr)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(jsonRes.stdout), &env); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, jsonRes.stdout)
		}
		if env["file"] != "files/abc123" || env["size_bytes"] != float64(len("hello-stream")) {
			t.Errorf("envelope = %#v", env)
		}
	})

	t.Run("follows same-host redirect and blocks untrusted redirect", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "safe"):
				http.Redirect(w, r, "/final-bytes", http.StatusFound)
			case r.URL.Path == "/final-bytes":
				w.Header().Set("Content-Type", "application/octet-stream")
				fmt.Fprint(w, "redirected-ok")
			case strings.Contains(r.URL.Path, "evil"):
				http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
			}
		}))
		defer server.Close()

		outFile := filepath.Join(t.TempDir(), "ok.bin")
		res := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "files", "download", "safe", "--out", outFile)...)
		if res.err != nil {
			t.Fatalf("safe redirect failed: %v\nstderr: %s", res.err, res.stderr)
		}
		data, _ := os.ReadFile(outFile)
		if string(data) != "redirected-ok" {
			t.Errorf("data = %q, want redirected-ok", string(data))
		}

		evilRes := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "files", "download", "evil", "--out", outFile)...)
		if got := exitCode(t, evilRes); got != 1 || !strings.Contains(evilRes.stderr, "untrusted host") {
			t.Errorf("untrusted redirect: exitCode=%d stderr=%s", got, evilRes.stderr)
		}
	})

	t.Run("dry-run keyless", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "never-created.bin")
		res := runCLI(t, t.TempDir(), nil, "--no-interactive", "--dry-run", "-o", "json", "files", "download", "files/abc123", "--out", outFile)
		if res.err != nil {
			t.Fatalf("dry-run failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		if len(previews) != 1 {
			t.Fatalf("previews = %d, want 1", len(previews))
		}
		if _, err := os.Stat(outFile); !os.IsNotExist(err) {
			t.Errorf("dry-run created output file %s", outFile)
		}
	})
}

func TestNamedProfiles(t *testing.T) {
	home := t.TempDir()

	// Default profile initially.
	cur := runCLI(t, home, nil, "--no-keyring", "profile", "current")
	if cur.err != nil || strings.TrimSpace(cur.stdout) != "default" {
		t.Fatalf("initial profile current = %q (err=%v, stderr=%s)", cur.stdout, cur.err, cur.stderr)
	}

	// Configure a "work" profile without affecting default.
	cfgRes := runCLI(t, home, nil, "--no-interactive", "--no-keyring", "--profile", "work", "configure", "--api-key", "work-secret-key-9999")
	if cfgRes.err != nil {
		t.Fatalf("configure --profile work failed: %v\nstderr: %s", cfgRes.err, cfgRes.stderr)
	}

	// Default whoami should still be unset.
	defWho := runCLI(t, home, nil, "--no-keyring", "-o", "json", "whoami")
	if defWho.err != nil {
		t.Fatalf("default whoami failed: %v\nstderr: %s", defWho.err, defWho.stderr)
	}
	if strings.Contains(defWho.stdout, "wo******99") {
		t.Errorf("work credential leaked into default profile: %s", defWho.stdout)
	}

	// --profile work whoami sees work config.
	workWho := runCLI(t, home, nil, "--no-keyring", "--profile", "work", "-o", "json", "whoami")
	if workWho.err != nil {
		t.Fatalf("work whoami failed: %v\nstderr: %s", workWho.err, workWho.stderr)
	}
	if !strings.Contains(workWho.stdout, "profiles/work/config.yaml") || !strings.Contains(workWho.stdout, "wo******99") {
		t.Errorf("work whoami missing profile config or key: %s", workWho.stdout)
	}

	// GEMINI_PROFILE=work selects work profile.
	envWho := runCLI(t, home, map[string]string{"GEMINI_PROFILE": "work"}, "--no-keyring", "-o", "json", "whoami")
	if envWho.err != nil || !strings.Contains(envWho.stdout, "profiles/work/config.yaml") {
		t.Fatalf("GEMINI_PROFILE=work whoami failed: err=%v stdout=%s stderr=%s", envWho.err, envWho.stdout, envWho.stderr)
	}

	// profile use work persists active profile; --profile default overrides it.
	useRes := runCLI(t, home, nil, "--no-keyring", "profile", "use", "work")
	if useRes.err != nil {
		t.Fatalf("profile use work failed: %v\nstderr: %s", useRes.err, useRes.stderr)
	}
	curAfter := runCLI(t, home, nil, "--no-keyring", "profile", "current")
	if strings.TrimSpace(curAfter.stdout) != "work" {
		t.Errorf("profile current = %q, want work", curAfter.stdout)
	}
	overrideWho := runCLI(t, home, nil, "--no-keyring", "--profile", "default", "-o", "json", "whoami")
	if strings.Contains(overrideWho.stdout, "profiles/work") {
		t.Errorf("--profile default did not override active profile: %s", overrideWho.stdout)
	}

	// profile list marks work active.
	listRes := runCLI(t, home, nil, "--no-keyring", "profile", "list")
	if listRes.err != nil || !strings.Contains(listRes.stdout, "* work") {
		t.Errorf("profile list = %q (err=%v)", listRes.stdout, listRes.err)
	}

	// profile delete dry-run does not delete.
	delDry := runCLI(t, home, nil, "--no-keyring", "--dry-run", "profile", "delete", "work")
	if delDry.err != nil {
		t.Fatalf("profile delete --dry-run failed: %v\nstderr: %s", delDry.err, delDry.stderr)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "gemini-api", "profiles", "work", "config.yaml")); err != nil {
		t.Fatalf("dry-run deleted profile config: %v", err)
	}

	// profile delete work removes directory and resets active profile to default.
	delRes := runCLI(t, home, nil, "--no-keyring", "profile", "delete", "work")
	if delRes.err != nil {
		t.Fatalf("profile delete work failed: %v\nstderr: %s", delRes.err, delRes.stderr)
	}
	curReset := runCLI(t, home, nil, "--no-keyring", "profile", "current")
	if strings.TrimSpace(curReset.stdout) != "default" {
		t.Errorf("profile current after delete = %q, want default", curReset.stdout)
	}

	// Invalid profile names and deleting default return exit 2.
	for _, tc := range [][]string{
		{"--profile", "../escape", "whoami"},
		{"profile", "delete", "default"},
	} {
		r := runCLI(t, home, nil, tc...)
		if got := exitCode(t, r); got != 2 {
			t.Errorf("%v: exitCode = %d, want 2\nstderr: %s", tc, got, r.stderr)
		}
	}
}

func TestAutoUploadOversizedMedia(t *testing.T) {
	// Helper that creates a sparse-or-filled regular file of exact size.
	writeSized := func(t *testing.T, dir, name string, size int64, prefix []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(prefix) > 0 {
			if _, err := f.Write(prefix); err != nil {
				f.Close()
				t.Fatal(err)
			}
		}
		if err := f.Truncate(size); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("analyze --auto-upload uploads oversized PDF, waits until ACTIVE, and sends URI", func(t *testing.T) {
		var uploadStarts, uploadChunks, filePolls, interactionsCalls atomic.Int32
		var interactionBody string

		var serverURL string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/upload/v1beta/files" && r.Header.Get("X-Goog-Upload-Command") == "start":
				uploadStarts.Add(1)
				w.Header().Set("X-Goog-Upload-Url", serverURL+"/upload/v1beta/files?upload_id=sess-big")
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/upload/v1beta/files" && r.URL.Query().Get("upload_id") == "sess-big":
				uploadChunks.Add(1)
				cmd := r.Header.Get("X-Goog-Upload-Command")
				if strings.Contains(cmd, "finalize") {
					w.Header().Set("X-Goog-Upload-Status", "final")
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"file":{"name":"files/bigpdf1","uri":"%s/v1beta/files/bigpdf1","mimeType":"application/pdf","state":"PROCESSING"}}`, serverURL)
				} else {
					w.Header().Set("X-Goog-Upload-Status", "active")
					w.WriteHeader(http.StatusOK)
				}
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/files/bigpdf1":
				filePolls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"name":"files/bigpdf1","uri":"%s/v1beta/files/bigpdf1","mimeType":"application/pdf","state":"ACTIVE"}`, serverURL)
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
				interactionsCalls.Add(1)
				buf := make([]byte, 1<<20)
				n, _ := r.Body.Read(buf)
				interactionBody = string(buf[:n])
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, completedInteraction("Large PDF summarized.", ""))
			default:
				http.Error(w, "unexpected request: "+r.Method+" "+r.URL.String(), http.StatusNotFound)
			}
		}))
		defer server.Close()
		serverURL = server.URL

		bigPDF := writeSized(t, t.TempDir(), "report.pdf", 15<<20, []byte("%PDF-1.4\n"))

		// Without --auto-upload: fails with exit 2 and mentions --auto-upload.
		noFlag := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "analyze", "-i", bigPDF, "Summarize")...)
		if got := exitCode(t, noFlag); got != 2 || !strings.Contains(noFlag.stderr, "--auto-upload") {
			t.Fatalf("without --auto-upload: exit=%d stderr=%s", got, noFlag.stderr)
		}

		// With --auto-upload: uploads 2 chunks, waits for ACTIVE, sends URI.
		res := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "--auto-upload", "analyze", "-i", bigPDF, "Summarize")...)
		if res.err != nil {
			t.Fatalf("analyze --auto-upload failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if strings.TrimSpace(res.stdout) != "Large PDF summarized." {
			t.Errorf("stdout = %q, want Large PDF summarized.", res.stdout)
		}
		if uploadStarts.Load() != 1 || uploadChunks.Load() != 2 || filePolls.Load() != 1 || interactionsCalls.Load() != 1 {
			t.Errorf("counts starts=%d chunks=%d polls=%d interactions=%d", uploadStarts.Load(), uploadChunks.Load(), filePolls.Load(), interactionsCalls.Load())
		}
		if !strings.Contains(interactionBody, "/v1beta/files/bigpdf1") || strings.Contains(interactionBody, `"data":`) {
			t.Errorf("interaction body should reference URI, not inline data: %s", interactionBody)
		}
	})

	t.Run("cumulative overflow uploads only overflowing input while keeping first inline", func(t *testing.T) {
		var uploadStarts, filePolls atomic.Int32
		var interactionBody string

		var serverURL string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/upload/v1beta/files" && r.Header.Get("X-Goog-Upload-Command") == "start":
				uploadStarts.Add(1)
				w.Header().Set("X-Goog-Upload-Url", serverURL+"/upload/v1beta/files?upload_id=sess-img2")
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/upload/v1beta/files" && r.URL.Query().Get("upload_id") == "sess-img2":
				if strings.Contains(r.Header.Get("X-Goog-Upload-Command"), "finalize") {
					w.Header().Set("X-Goog-Upload-Status", "final")
					w.Header().Set("Content-Type", "application/json")
					// Already ACTIVE on finalize -> zero poll GETs needed.
					fmt.Fprintf(w, `{"file":{"name":"files/imgtwo","uri":"%s/v1beta/files/imgtwo","mimeType":"image/png","state":"ACTIVE"}}`, serverURL)
				} else {
					w.Header().Set("X-Goog-Upload-Status", "active")
					w.WriteHeader(http.StatusOK)
				}
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/files/"):
				filePolls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"name":"files/imgtwo","uri":"%s/v1beta/files/imgtwo","mimeType":"image/png","state":"ACTIVE"}`, serverURL)
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
				var raw json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&raw)
				interactionBody = string(raw)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, completedInteraction("Compared two images.", ""))
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.String(), http.StatusNotFound)
			}
		}))
		defer server.Close()
		serverURL = server.URL

		dir := t.TempDir()
		img1 := writeSized(t, dir, "a.png", 10<<20, []byte{0x89, 'P', 'N', 'G'})
		img2 := writeSized(t, dir, "b.png", 10<<20, []byte{0x89, 'P', 'N', 'G'})

		res := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "--auto-upload", "generate", "-i", img1, "-i", img2, "Compare", "--stream=false", "--jq", ".status")...)
		if res.err != nil {
			t.Fatalf("generate --auto-upload failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if uploadStarts.Load() != 1 {
			t.Errorf("uploadStarts = %d, want 1 (only overflowing second image)", uploadStarts.Load())
		}
		if filePolls.Load() != 0 {
			t.Errorf("filePolls = %d, want 0 when finalize already returns ACTIVE", filePolls.Load())
		}
		if !strings.Contains(interactionBody, "/v1beta/files/imgtwo") || !strings.Contains(interactionBody, `"data":`) {
			t.Errorf("expected both inline first image and URI second image in body")
		}
	})

	t.Run("dry-run keyless previews upload chunks and interaction without network", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		bigAudio := writeSized(t, t.TempDir(), "podcast.mp3", 15<<20, []byte("ID3"))
		args := []string{
			"--server-url", server.URL, "--api-version", "v1beta",
			"--no-interactive", "--no-retries", "--color", "never",
			"--dry-run", "-o", "json", "--auto-upload",
			"analyze", "-i", bigAudio, "Summarize",
		}
		res := runCLI(t, t.TempDir(), nil, args...)
		if res.err != nil {
			t.Fatalf("dry-run --auto-upload failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if hits.Load() != 0 {
			t.Fatalf("dry-run hit server %d times", hits.Load())
		}
		previews := dryRunPreviewLines(t, res.stdout)
		// 1 start + 2 upload chunks (8 MiB + 7 MiB) + 1 interaction POST = 4 requests.
		if len(previews) != 4 {
			t.Fatalf("previews = %d, want 4\nstdout:\n%s", len(previews), res.stdout)
		}
		lastReq := previews[3]["request"].(map[string]any)
		bodyJSON, _ := json.Marshal(lastReq["body"])
		if !strings.Contains(string(bodyJSON), "files/dry-run-auto-upload") {
			t.Errorf("last preview body missing placeholder URI: %s", string(bodyJSON))
		}
	})

	t.Run("decide --auto-upload dry-run previews upload and decision request", func(t *testing.T) {
		bigImg := writeSized(t, t.TempDir(), "frame.jpg", 15<<20, []byte{0xFF, 0xD8, 0xFF})
		res := runCLI(t, t.TempDir(), nil,
			"--no-interactive", "--no-retries", "--color", "never",
			"--dry-run", "-o", "json", "--auto-upload",
			"decide", "-i", bigImg, "Is a package visible?",
		)
		if res.err != nil {
			t.Fatalf("decide --auto-upload dry-run failed: %v\nstderr: %s", res.err, res.stderr)
		}
		previews := dryRunPreviewLines(t, res.stdout)
		if len(previews) != 4 {
			t.Fatalf("decide previews = %d, want 4", len(previews))
		}
	})

	t.Run("oversized text file still fails with exit 2 even with --auto-upload", func(t *testing.T) {
		bigText := writeSized(t, t.TempDir(), "huge.txt", 20<<20, []byte("hello\n"))
		res := runCLI(t, t.TempDir(), nil,
			"--no-interactive", "--dry-run", "--auto-upload",
			"analyze", "-i", bigText, "Summarize",
		)
		if got := exitCode(t, res); got != 2 {
			t.Fatalf("oversized text exit = %d, want 2\nstderr: %s", got, res.stderr)
		}
	})
}
