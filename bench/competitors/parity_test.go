package competitors_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var rivals = []string{"origo", "nethttp", "chi", "gin", "echo", "huma", "rivaas"}

func TestCompetitorContracts(t *testing.T) {
	tmp := t.TempDir()
	client := &http.Client{Timeout: 5 * time.Second}

	for _, rival := range rivals {
		t.Run(rival, func(t *testing.T) {
			bin := filepath.Join(tmp, rival)
			var buildCmd *exec.Cmd
			if rival == "origo" {
				buildCmd = exec.Command("go", "-C", "../..", "build", "-o", bin, "./bench/stress")
			} else {
				buildCmd = exec.Command("go", "build", "-o", bin, "./cmd/"+rival)
			}
			if out, err := buildCmd.CombinedOutput(); err != nil {
				t.Fatalf("build %s: %v\n%s", rival, err, out)
			}

			cmd := exec.Command(bin, "-addr=127.0.0.1:0", "-metrics-addr=127.0.0.1:0")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()

			type readyMsg struct {
				httpAddr, metricsAddr string
				err                   error
			}
			ch := make(chan readyMsg, 1)
			go func() {
				sc := bufio.NewScanner(stdout)
				var msg readyMsg
				if sc.Scan() {
					msg.httpAddr = sc.Text()
				}
				if sc.Scan() {
					msg.metricsAddr = sc.Text()
				}
				msg.err = sc.Err()
				ch <- msg
			}()

			var httpAddr, metricsAddr string
			select {
			case msg := <-ch:
				if msg.err != nil {
					t.Fatalf("readiness err: %v\nstderr: %s", msg.err, stderr.String())
				}
				if msg.httpAddr == "" || msg.metricsAddr == "" {
					t.Fatalf("incomplete readiness stdout: http=%q metrics=%q stderr=%s", msg.httpAddr, msg.metricsAddr, stderr.String())
				}
				httpAddr, metricsAddr = msg.httpAddr, msg.metricsAddr
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for %s readiness\nstderr: %s", rival, stderr.String())
			}

			baseURL := "http://" + httpAddr

			// 1. Valid endpoints
			assertReq(t, client, http.MethodGet, baseURL+"/ping", "", http.StatusOK, "application/json", func(t *testing.T, body string) {
				if strings.TrimSpace(body) != "true" {
					t.Fatalf("ping body = %q, want true", body)
				}
			})

			assertReq(t, client, http.MethodGet, baseURL+"/jobs/42?limit=10", "", http.StatusOK, "application/json", func(t *testing.T, body string) {
				var got map[string]any
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatal(err)
				}
				if got["id"] != "42" || got["limit"] != float64(10) {
					t.Fatalf("jobs/42 body = %s", body)
				}
			})

			assertReq(t, client, http.MethodPost, baseURL+"/jobs", `{"name":"alpha","delay":"25ms","priority":3}`, http.StatusOK, "application/json", func(t *testing.T, body string) {
				var got map[string]any
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatal(err)
				}
				if got["name"] != "alpha" || got["delay"] != "25ms" || got["priority"] != float64(3) {
					t.Fatalf("POST /jobs body = %s", body)
				}
			})

			assertReq(t, client, http.MethodGet, baseURL+"/errors/42", "", http.StatusNotFound, "application/problem+json", func(t *testing.T, body string) {
				var got map[string]any
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatal(err)
				}
				if got["code"] != "job_missing" || got["id"] != "42" {
					t.Fatalf("errors/42 body = %s", body)
				}
			})

			assertReq(t, client, http.MethodPost, baseURL+"/echo/large", `{"items":[{"id":42,"name":"alpha"}]}`, http.StatusOK, "application/json", func(t *testing.T, body string) {
				var got struct {
					Items []struct {
						ID   int    `json:"id"`
						Name string `json:"name"`
					} `json:"items"`
				}
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatal(err)
				}
				if len(got.Items) != 1 || got.Items[0].ID != 42 || got.Items[0].Name != "alpha" {
					t.Fatalf("echo/large body = %s", body)
				}
			})

			assertReq(t, client, http.MethodGet, baseURL+"/list?n=1000", "", http.StatusOK, "application/json", func(t *testing.T, body string) {
				var got []struct {
					ID   int    `json:"id"`
					Name string `json:"name"`
				}
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatal(err)
				}
				if len(got) != 1000 || got[999].ID != 999 || got[999].Name != "benchmark item" {
					t.Fatalf("list len=%d last=%+v", len(got), got[len(got)-1])
				}
			})

			assertReq(t, client, http.MethodGet, baseURL+"/mw/example", "", http.StatusOK, "application/json", func(t *testing.T, body string) {
				var got map[string]any
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatal(err)
				}
				if got["job"] != "EXAMPLE" || got["depth"] != float64(5) {
					t.Fatalf("mw/example body = %s", body)
				}
			})

			// 2. Invalid input rejection (4xx)
			for _, bad := range []struct {
				name, method, target, body string
			}{
				{"short name", http.MethodPost, "/jobs", `{"name":"ab","delay":"25ms","priority":3}`},
				{"priority out of range", http.MethodPost, "/jobs", `{"name":"alpha","delay":"25ms","priority":9}`},
				{"delay too small", http.MethodPost, "/jobs", `{"name":"alpha","delay":"1ms","priority":3}`},
				{"delay invalid", http.MethodPost, "/jobs", `{"name":"alpha","delay":"nope","priority":3}`},
				{"malformed json", http.MethodPost, "/jobs", `{"name":`},
				{"list n too large", http.MethodGet, "/list?n=1001", ""},
				{"invalid query int", http.MethodGet, "/jobs/42?limit=abc", ""},
			} {
				t.Run("reject_"+bad.name, func(t *testing.T) {
					req, err := http.NewRequest(bad.method, baseURL+bad.target, strings.NewReader(bad.body))
					if err != nil {
						t.Fatal(err)
					}
					if bad.body != "" {
						req.Header.Set("Content-Type", "application/json")
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					_ = resp.Body.Close()
					if resp.StatusCode < 400 || resp.StatusCode >= 500 {
						t.Fatalf("%s: status = %d, want 4xx", bad.name, resp.StatusCode)
					}
				})
			}

			// 3. Strictness checks
			const overLimitPrefix = `{"name":"`
			const overLimitSuffix = `","delay":"25ms","priority":3}`
			overLimitBody := overLimitPrefix +
				strings.Repeat("a", (1<<20)+64-len(overLimitPrefix)-len(overLimitSuffix)) +
				overLimitSuffix
			for _, strict := range []struct {
				name        string
				method      string
				target      string
				contentType string
				body        string
				wantCodes   []int
			}{
				{
					name:        "unknown key on POST /jobs",
					method:      http.MethodPost,
					target:      "/jobs",
					contentType: "application/json",
					body:        `{"name":"alpha","delay":"25ms","priority":3,"extra":123}`,
					wantCodes:   []int{http.StatusBadRequest, http.StatusUnprocessableEntity},
				},
				{
					name:        "unknown key on POST /echo/large",
					method:      http.MethodPost,
					target:      "/echo/large",
					contentType: "application/json",
					body:        `{"items":[{"id":1,"name":"a"}],"extra":1}`,
					wantCodes:   []int{http.StatusBadRequest, http.StatusUnprocessableEntity},
				},
				{
					name:        "unknown key in item on POST /echo/large",
					method:      http.MethodPost,
					target:      "/echo/large",
					contentType: "application/json",
					body:        `{"items":[{"id":1,"name":"a","extra":1}]}`,
					wantCodes:   []int{http.StatusBadRequest, http.StatusUnprocessableEntity},
				},
				{
					name:        "trailing garbage on POST /jobs",
					method:      http.MethodPost,
					target:      "/jobs",
					contentType: "application/json",
					body:        `{"name":"alpha","delay":"25ms","priority":3} trailing`,
					wantCodes:   []int{http.StatusBadRequest},
				},
				{
					name:        "wrong content-type on POST /jobs",
					method:      http.MethodPost,
					target:      "/jobs",
					contentType: "text/plain",
					body:        `{"name":"alpha","delay":"25ms","priority":3}`,
					wantCodes:   []int{http.StatusBadRequest, http.StatusUnsupportedMediaType},
				},
				{
					name:        "body over 1 MiB on POST /jobs",
					method:      http.MethodPost,
					target:      "/jobs",
					contentType: "application/json",
					body:        overLimitBody,
					wantCodes:   []int{http.StatusRequestEntityTooLarge},
				},
			} {
				t.Run("strict_"+strict.name, func(t *testing.T) {
					req, err := http.NewRequest(strict.method, baseURL+strict.target, strings.NewReader(strict.body))
					if err != nil {
						t.Fatal(err)
					}
					if strict.contentType != "" {
						req.Header.Set("Content-Type", strict.contentType)
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					raw, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if !slices.Contains(strict.wantCodes, resp.StatusCode) {
						t.Fatalf("%s: status = %d, want one of %v; body = %s", strict.name, resp.StatusCode, strict.wantCodes, string(raw))
					}
				})
			}

			// 4. Single-write / no-2KiB-chunking check on GET /list?n=1000
			t.Run("list_single_write", func(t *testing.T) {
				assertListSingleWrite(t, httpAddr)
			})

			// 5. Metrics listener contract
			wantMetricKeys := []string{
				"gomaxprocs",
				"/gc/heap/allocs:bytes",
				"/gc/heap/allocs:objects",
				"/memory/classes/heap/objects:bytes",
				"/sched/goroutines:goroutines",
				"/gc/cycles/total:gc-cycles",
				"/sched/pauses/total/gc:seconds",
				"/cpu/classes/gc/total:cpu-seconds",
				"/cpu/classes/total:cpu-seconds",
			}
			for _, mpath := range []string{"/metrics", "/metrics/gc"} {
				resp, err := client.Get("http://" + metricsAddr + mpath)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("%s: status=%d err=%v", mpath, resp.StatusCode, err)
				}
				var snapshot map[string]json.RawMessage
				if err := json.Unmarshal(body, &snapshot); err != nil {
					t.Fatal(err)
				}
				for _, k := range wantMetricKeys {
					if _, ok := snapshot[k]; !ok {
						t.Fatalf("%s missing metric key %q", mpath, k)
					}
				}
			}
		})
	}
}

func assertReq(t *testing.T, client *http.Client, method, target, reqBody string, wantStatus int, wantCT string, check func(t *testing.T, body string)) {
	t.Helper()
	var bodyReader io.Reader
	if reqBody != "" {
		bodyReader = strings.NewReader(reqBody)
	}
	req, err := http.NewRequest(method, target, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	if reqBody != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status = %d, want %d; body = %s", method, target, resp.StatusCode, wantStatus, string(raw))
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, wantCT) {
		t.Fatalf("%s %s Content-Type = %q, want prefix %q", method, target, ct, wantCT)
	}
	check(t, string(raw))
}

func assertListSingleWrite(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := io.WriteString(conn, "GET /list?n=1000 HTTP/1.1\r\nHost: "+addr+"\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	br := bufio.NewReader(conn)
	tp := textproto.NewReader(br)
	statusLine, err := tp.ReadLine()
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200") {
		t.Fatalf("status line = %q, want HTTP/1.1 200", statusLine)
	}
	hdr, err := tp.ReadMIMEHeader()
	if err != nil {
		t.Fatalf("read headers: %v", err)
	}
	if clStr := hdr.Get("Content-Length"); clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil || cl < 30000 {
			t.Fatalf("Content-Length = %q (parsed %d, err %v), want >= 30000", clStr, cl, err)
		}
		return
	}
	if strings.Contains(strings.ToLower(hdr.Get("Transfer-Encoding")), "chunked") {
		chunkLine, err := tp.ReadLine()
		if err != nil {
			t.Fatalf("read first chunk header: %v", err)
		}
		sizeHex, _, _ := strings.Cut(chunkLine, ";")
		chunkSize, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
		if err != nil || chunkSize < 30000 {
			t.Fatalf("first chunk size = %q (parsed %d, err %v), want >= 30000", chunkLine, chunkSize, err)
		}
		return
	}
	t.Fatalf("response had neither Content-Length >= 30000 nor chunked Transfer-Encoding: %v", hdr)
}
