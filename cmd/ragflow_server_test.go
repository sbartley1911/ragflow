//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ragflow/internal/common"
	"ragflow/internal/server"
	"ragflow/internal/storage"
)

func parseArgsForTest(t *testing.T, argv ...string) (*serverArgs, error) {
	t.Helper()
	orig := os.Args
	os.Args = append([]string{"ragflow_server"}, argv...)
	defer func() { os.Args = orig }()
	return parseArgs()
}

func TestParseArgsMigrateSelectsMode(t *testing.T) {
	args, err := parseArgsForTest(t, "--migrate")
	if err != nil {
		t.Fatalf("parseArgs(--migrate) error = %v", err)
	}
	if args.mode == nil || *args.mode != "migrate" {
		t.Fatalf("mode = %v, want migrate", args.mode)
	}
}

func TestParseArgsLogLevel(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error"} {
		for _, argv := range [][]string{{"--api", "--log-level", level}, {"--migrate", "--log-level=" + level}} {
			args, err := parseArgsForTest(t, argv...)
			if err != nil {
				t.Fatalf("parseArgs(%v) error = %v", argv, err)
			}
			if got := selectedLogLevel(args, "info"); got != level {
				t.Errorf("selectedLogLevel(%v) = %q, want %q", argv, got, level)
			}
		}
	}

	for _, argv := range [][]string{{"--api", "--log-level"}, {"--api", "--log-level=trace"}, {"--api", "--log-level", "fatal"}} {
		if _, err := parseArgsForTest(t, argv...); err == nil {
			t.Errorf("parseArgs(%v) error = nil, want error", argv)
		}
	}
}

func TestSelectedLogLevelPrecedence(t *testing.T) {
	args, err := parseArgsForTest(t, "--api")
	if err != nil {
		t.Fatalf("parseArgs(--api) error = %v", err)
	}
	if got := selectedLogLevel(args, ""); got != "info" {
		t.Errorf("default log level = %q, want info", got)
	}
	if got := selectedLogLevel(args, "info"); got != "info" {
		t.Errorf("configured log level = %q, want info", got)
	}

	args, err = parseArgsForTest(t, "--api", "--log-level", "error")
	if err != nil {
		t.Fatalf("parseArgs with --log-level error = %v", err)
	}
	if got := selectedLogLevel(args, "info"); got != "error" {
		t.Errorf("--log-level log level = %q, want error", got)
	}
	if _, err = parseArgsForTest(t, "--api", "--debug"); err == nil {
		t.Error("parseArgs(--debug) error = nil, want unknown parameter error")
	}
}

// Mode flags share a single slot, so the last one passed wins. Putting
// --migrate next to a server mode is not a runtime conflict, so it must not
// be rejected.
func TestParseArgsMigrateFollowsLastModeWins(t *testing.T) {
	for _, mode := range []string{"--api", "--admin", "--ingestor", "--syncer"} {
		want := strings.TrimPrefix(mode, "--")

		args, err := parseArgsForTest(t, mode, "--migrate")
		if err != nil {
			t.Fatalf("parseArgs(%s --migrate) error = %v", mode, err)
		}
		if args.mode == nil || *args.mode != "migrate" {
			t.Errorf("parseArgs(%s --migrate) mode = %v, want migrate", mode, args.mode)
		}

		args, err = parseArgsForTest(t, "--migrate", mode)
		if err != nil {
			t.Fatalf("parseArgs(--migrate %s) error = %v", mode, err)
		}
		if args.mode == nil || *args.mode != want {
			t.Errorf("parseArgs(--migrate %s) mode = %v, want %s", mode, args.mode, want)
		}
	}
}

func TestParseArgsKeepsMCPOutOfCLI(t *testing.T) {
	t.Setenv("RAGFLOW_MCP_PORT", "invalid")
	for _, mode := range []string{"--api", "--admin", "--ingestor", "--syncer", "--migrate", "--help", "--version"} {
		if _, err := parseArgsForTest(t, mode); err != nil {
			t.Fatalf("%s depends on MCP environment: %v", mode, err)
		}
	}
	for _, flag := range []string{"--enable-mcpserver", "--mcp-host=localhost", "--mcp-port=9382", "--mcp-mode=host", "--mcp-host-api-key=unused", "--transport-sse-enabled", "--no-transport-sse-enabled", "--transport-streamable-http-enabled", "--no-transport-streamable-http-enabled", "--json-response", "--no-json-response"} {
		if _, err := parseArgsForTest(t, "--api", flag); err == nil {
			t.Fatalf("obsolete MCP flag accepted: %s", flag)
		}
	}
}

func TestMainMigrateReachesConfiguration(t *testing.T) {
	if os.Getenv("RAGFLOW_TEST_MIGRATE_MAIN") == "1" {
		os.Args = append([]string{os.Args[0]}, os.Args[len(os.Args)-3:]...)
		main()
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainMigrateReachesConfiguration$", "--", "--migrate", "--config", filepath.Join(dir, "missing.yaml"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "RAGFLOW_TEST_MIGRATE_MAIN=1")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "initialize configuration") || strings.Contains(string(output), "Usage:") {
		t.Fatalf("migration did not reach config: %v\n%s", err, output)
	}
}

func TestHandleStorageInitConnectErrorContinues(t *testing.T) {
	// Connect/AWS-load failures must not take the Fatal branch. With a nil
	// logger, Error is a no-op and Fatal would panic; returning proves the
	// sentinel check left the historical log-and-continue path.
	handleStorageInitError(fmt.Errorf("failed to load AWS config: connection refused"))
}

func TestStorageInitValidYAML(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "service_conf.yaml")
	yaml := `general:
  storage_engine: s3
s3:
  access_key: access
  secret_key: secret
  region_name: us-east-1
  addressing_style: path
`
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.Init(cfgPath); err != nil {
		t.Fatalf("server.Init: %v", err)
	}
	if err := storage.Init(t.Context()); err != nil {
		t.Fatalf("storage.Init valid YAML: %v", err)
	}
	if storage.GetStorageFactory().GetStorage() == nil {
		t.Fatal("storage.Init succeeded with nil factory storage")
	}
}

func TestInvalidStorageConfigStopsStartup(t *testing.T) {
	const raw = "leak-me-not-xyzzy"
	if os.Getenv("RAGFLOW_TEST_INVALID_STORAGE_CONFIG") == "1" {
		cfgPath := os.Getenv("RAGFLOW_TEST_CONFIG")
		if cfgPath == "" {
			fmt.Fprintln(os.Stderr, "RAGFLOW_TEST_CONFIG is empty")
			os.Exit(2)
		}
		if err := common.InitLogger("error", common.FileOutput{}, "test"); err != nil {
			fmt.Fprintf(os.Stderr, "init logger: %v\n", err)
			os.Exit(2)
		}
		if err := server.Init(cfgPath); err != nil {
			fmt.Fprintf(os.Stderr, "server.Init: %v\n", err)
			os.Exit(2)
		}
		err := storage.Init(context.Background())
		if err == nil {
			fmt.Fprintln(os.Stderr, "storage.Init error = nil, want invalid config")
			os.Exit(2)
		}
		if !errors.Is(err, storage.ErrInvalidConfig) {
			fmt.Fprintf(os.Stderr, "storage.Init err = %v, want ErrInvalidConfig\n", err)
			os.Exit(2)
		}
		handleStorageInitError(err)
		os.Exit(2)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "service_conf.yaml")
	// Invalid style and no credentials, so LoadDefaultConfig would also fail.
	// Validation must still return ErrInvalidConfig (order pin).
	yaml := fmt.Sprintf("general:\n  storage_engine: s3\ns3:\n  addressing_style: %q\n", raw)
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInvalidStorageConfigStopsStartup$")
	cmd.Env = append(os.Environ(),
		"RAGFLOW_TEST_INVALID_STORAGE_CONFIG=1",
		"RAGFLOW_TEST_CONFIG="+cfgPath,
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_PROFILE=bug255-missing-profile",
		"AWS_CONFIG_FILE="+filepath.Join(dir, "no-such-aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE="+filepath.Join(dir, "no-such-aws-creds"),
		"AWS_ACCESS_KEY_ID=",
		"AWS_SECRET_ACCESS_KEY=",
		"AWS_SESSION_TOKEN=",
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("subprocess exited 0, want 1\n%s", output)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("subprocess error type %T: %v\n%s", err, err, output)
	}
	if exitErr.ExitCode() != 1 {
		t.Fatalf("exit code %d, want 1\n%s", exitErr.ExitCode(), output)
	}
	log := string(output)
	if strings.Contains(log, raw) {
		t.Fatalf("log contains raw addressing_style value %q:\n%s", raw, log)
	}
	fatalLines := 0
	for _, line := range strings.Split(strings.TrimRight(log, "\n"), "\n") {
		if strings.Contains(line, "\tfatal\t") {
			fatalLines++
			if !strings.Contains(line, "invalid storage configuration") {
				t.Fatalf("fatal line is not the storage-config diagnostic:\n%s", line)
			}
		}
	}
	if fatalLines != 1 {
		t.Fatalf("fatal diagnostic lines = %d, want 1\n%s", fatalLines, log)
	}
}
