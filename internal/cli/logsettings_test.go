// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/regtest"
)

// The log format is text unless set to json, by the flag or by the
// variable, and the flag wins. With nothing set, the server's lines are the
// text lines they always were.
func TestServeLogFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		env   map[string]string
		flags []string
		json  bool
	}{
		{"text by default", nil, nil, false},
		{"json by the flag", nil, []string{"--log-format", "json"}, true},
		{"json by the variable", map[string]string{"REGISTRY_LOG_FORMAT": "json"}, nil, true},
		{"the flag wins over the variable", map[string]string{"REGISTRY_LOG_FORMAT": "json"}, []string{"--log-format", "text"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"REGISTRY_ADMIN_TOKEN": "md_admin_token_for_the_log_format_test"}
			for k, v := range tc.env {
				env[k] = v
			}
			logs, addr, stop := regtest.RunServe(t, Run, t.TempDir(), env, tc.flags...)
			if addr == "" {
				t.Fatalf("serve did not start:\n%s", logs.String())
			}
			stop()
			got := strings.TrimSpace(logs.String())
			for _, line := range strings.Split(got, "\n") {
				var doc map[string]any
				isJSON := json.Unmarshal([]byte(line), &doc) == nil
				if isJSON != tc.json {
					t.Fatalf("a line is not in the format asked for (json %v): %s", tc.json, line)
				}
				if isJSON && (doc["level"] == nil || doc["msg"] == nil || doc["time"] == nil) {
					t.Fatalf("a JSON line lacks time, level or msg: %s", line)
				}
			}
			want := `level=INFO msg="registry listening" addr=`
			if tc.json {
				want = `"level":"INFO","msg":"registry listening","addr":`
			}
			if !strings.Contains(got, want) {
				t.Fatalf("the log lacks %s:\n%s", want, got)
			}
		})
	}
}

// A format or level the server does not know stops it at start, with a
// usage error naming the setting and the values it takes.
func TestServeRefusesAnUnknownLogSetting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		env   map[string]string
		flags []string
		want  []string
	}{
		{"format by flag", nil, []string{"--log-format", "logfmt"}, []string{"REGISTRY_LOG_FORMAT (--log-format)", "text or json", `"logfmt"`}},
		{"format by variable", map[string]string{"REGISTRY_LOG_FORMAT": "JSONL"}, nil, []string{"REGISTRY_LOG_FORMAT (--log-format)", `"JSONL"`}},
		{"level by flag", nil, []string{"--log-level", "verbose"}, []string{"REGISTRY_LOG_LEVEL (--log-level)", "debug, info, warn or error", `"verbose"`}},
		{"level by variable", map[string]string{"REGISTRY_LOG_LEVEL": "warning"}, nil, []string{"REGISTRY_LOG_LEVEL (--log-level)", `"warning"`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"REGISTRY_ADMIN_TOKEN": "md_admin_token_for_the_log_setting_test"}
			for k, v := range tc.env {
				env[k] = v
			}
			code, errOut := serveOnce(t, env, tc.flags...)
			if code != 2 {
				t.Fatalf("exit code %d, want 2 (a usage error):\n%s", code, errOut)
			}
			for _, want := range tc.want {
				if !strings.Contains(errOut, want) {
					t.Errorf("the error does not say %s:\n%s", want, errOut)
				}
			}
		})
	}
}

// The level is the least severe line written; the names are read in any
// case.
func TestNewLoggerLevels(t *testing.T) {
	t.Parallel()
	tests := []struct {
		level string
		want  []string // of debug, info, warn, error: the lines written
	}{
		{"debug", []string{"debug", "info", "warn", "error"}},
		{"info", []string{"info", "warn", "error"}},
		{"INFO", []string{"info", "warn", "error"}},
		{"warn", []string{"warn", "error"}},
		{"error", []string{"error"}},
	}
	for _, tc := range tests {
		t.Run(tc.level, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			log, err := newLogger(&out, "text", tc.level)
			if err != nil {
				t.Fatal(err)
			}
			log.Debug("debug")
			log.Info("info")
			log.Warn("warn")
			log.Error("error")
			var got []string
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				_, msg, _ := strings.Cut(line, "msg=")
				got = append(got, msg)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("level %s wrote %v, want %v", tc.level, got, tc.want)
			}
		})
	}
	if _, err := newLogger(&bytes.Buffer{}, "text", ""); !errors.As(err, new(usageError)) {
		t.Fatalf("an empty level is %v, want a usage error", err)
	}
}

// The access log is off unless turned on, by the flag or by the variable.
func TestServeAccessLogSetting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		env   map[string]string
		flags []string
		on    bool
	}{
		{"off by default", nil, nil, false},
		{"on by the flag", nil, []string{"--access-log"}, true},
		{"on by the variable", map[string]string{"REGISTRY_ACCESS_LOG": "on"}, nil, true},
		{"the flag wins over the variable", map[string]string{"REGISTRY_ACCESS_LOG": "true"}, []string{"--access-log=false"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"REGISTRY_ADMIN_TOKEN": "md_admin_token_for_the_access_log_test"}
			for k, v := range tc.env {
				env[k] = v
			}
			logs, addr, stop := regtest.RunServe(t, Run, t.TempDir(), env, tc.flags...)
			if addr == "" {
				t.Fatalf("serve did not start:\n%s", logs.String())
			}
			if code := regtest.Status(t, "http://"+addr+"/api/v1/repos", ""); code != 200 {
				t.Fatalf("listing repositories: %d", code)
			}
			stop() // every request has been answered, and logged, once it has stopped
			const line = `msg=request method=GET route=api path=/api/v1/repos status=200`
			if got := strings.Contains(logs.String(), line); got != tc.on {
				t.Fatalf("access line logged %v, want %v:\n%s", got, tc.on, logs.String())
			}
		})
	}
}

// A duration is a number of milliseconds in a JSON line, which is what
// those who parse it expect, and stays readable ("1.5s") in a text line.
func TestLoggedDurationsAreMillisecondsInJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		took time.Duration
		json float64
		text string
	}{
		{"seconds", 1500 * time.Millisecond, 1500, "took=1.5s"},
		{"less than a millisecond", 250 * time.Microsecond, 0.25, "took=250µs"},
		{"nothing", 0, 0, "took=0s"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			log, err := newLogger(&out, "json", "info")
			if err != nil {
				t.Fatal(err)
			}
			log.Info("done", "took", tc.took)
			var line struct {
				Took *float64 `json:"took"`
			}
			if err := json.Unmarshal(out.Bytes(), &line); err != nil {
				t.Fatalf("%v in %s", err, out.String())
			}
			if line.Took == nil || *line.Took != tc.json {
				t.Fatalf("took in %s; want %v milliseconds", out.String(), tc.json)
			}

			out.Reset()
			if log, err = newLogger(&out, "text", "info"); err != nil {
				t.Fatal(err)
			}
			log.Info("done", "took", tc.took)
			if !strings.Contains(out.String(), tc.text) {
				t.Fatalf("text line %q; want it to contain %q", out.String(), tc.text)
			}
		})
	}
}
