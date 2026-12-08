package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestParseCommand(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    command
		wantErr bool
	}{
		{name: "serve", want: commandServe},
		{name: "healthcheck", args: []string{"-healthcheck"}, want: commandHealthcheck},
		{name: "healthcheck false", args: []string{"-healthcheck=false"}, want: commandServe},
		{name: "rollback", args: []string{"migrate", "rollback"}, want: commandRollback},
		{name: "missing subcommand", args: []string{"migrate"}, wantErr: true},
		{name: "unknown subcommand", args: []string{"migrate", "up"}, wantErr: true},
		{name: "extra argument", args: []string{"migrate", "rollback", "extra"}, wantErr: true},
		{name: "mixed healthcheck first", args: []string{"-healthcheck", "migrate", "rollback"}, wantErr: true},
		{name: "mixed healthcheck last", args: []string{"migrate", "rollback", "-healthcheck"}, wantErr: true},
		{name: "unknown flag", args: []string{"-unknown"}, wantErr: true},
		{name: "unknown argument", args: []string{"serve"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseCommand(test.args)
			if (err != nil) != test.wantErr || err == nil && got != test.want {
				t.Fatalf("parseCommand(%q) = %v, %v; want %v, error %t", test.args, got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestRollbackDispatchBeforeHTTPConfig(t *testing.T) {
	output, err := runServerCommand(t, "", "migrate", "rollback")
	if err == nil || !strings.Contains(string(output), "DATABASE_URL is required") {
		t.Fatalf("rollback output = %q, error = %v; want missing DATABASE_URL error", output, err)
	}
	if strings.Contains(string(output), "HTTP_PORT") {
		t.Fatalf("rollback unexpectedly parsed HTTP config: %s", output)
	}
}

func TestServerCommandHelpAndUsageError(t *testing.T) {
	output, err := runServerCommand(t, "", "--help")
	if err != nil || !strings.Contains(string(output), commandUsage) {
		t.Fatalf("help output = %q, error = %v", output, err)
	}
	output, err = runServerCommand(t, "", "migrate", "rollback", "extra")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(output), commandUsage) {
		t.Fatalf("invalid command output = %q, error = %v", output, err)
	}
}

func TestServerCommandProcess(t *testing.T) {
	if os.Getenv("MELOTROVE_TEST_COMMAND_PROCESS") != "1" {
		return
	}
	os.Args = append(os.Args[:1], os.Args[3:]...)
	main()
}

func runServerCommand(t *testing.T, dsn string, args ...string) ([]byte, error) {
	t.Helper()
	processArgs := append([]string{"-test.run=^TestServerCommandProcess$", "--"}, args...)
	cmd := exec.CommandContext(t.Context(), os.Args[0], processArgs...)
	cmd.Env = append(os.Environ(), "MELOTROVE_TEST_COMMAND_PROCESS=1", "DATABASE_URL="+dsn, "HTTP_PORT=invalid")
	return cmd.CombinedOutput()
}

func TestRollbackValidationAndCancellation(t *testing.T) {
	for _, dsn := range []string{"", " \t"} {
		if err := rollback(context.Background(), dsn); err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") {
			t.Errorf("rollback with missing DSN %q: %v", dsn, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rollback(ctx, "postgres://unused"); !errors.Is(err, context.Canceled) {
		t.Errorf("rollback with canceled context: %v", err)
	}
}

func TestRuntimeConfigFromEnv(t *testing.T) {
	tests := []struct {
		name        string
		environment map[string]string
		wantAddress string
		wantHealth  string
		wantErr     bool
	}{
		{name: "defaults", wantAddress: "0.0.0.0:8080", wantHealth: "http://127.0.0.1:8080/health/ready"},
		{name: "custom IPv4", environment: map[string]string{"HTTP_BIND_ADDRESS": "127.0.0.1", "HTTP_PORT": "9090"}, wantAddress: "127.0.0.1:9090", wantHealth: "http://127.0.0.1:9090/health/ready"},
		{name: "specific IPv4", environment: map[string]string{"HTTP_BIND_ADDRESS": "192.0.2.1", "HTTP_PORT": "9090"}, wantAddress: "192.0.2.1:9090", wantHealth: "http://192.0.2.1:9090/health/ready"},
		{name: "IPv6", environment: map[string]string{"HTTP_BIND_ADDRESS": "::1", "HTTP_PORT": "8081"}, wantAddress: "[::1]:8081", wantHealth: "http://[::1]:8081/health/ready"},
		{name: "specific IPv6", environment: map[string]string{"HTTP_BIND_ADDRESS": "2001:db8::1", "HTTP_PORT": "8081"}, wantAddress: "[2001:db8::1]:8081", wantHealth: "http://[2001:db8::1]:8081/health/ready"},
		{name: "invalid bind address", environment: map[string]string{"HTTP_BIND_ADDRESS": "localhost"}, wantErr: true},
		{name: "zoned IPv6 bind address", environment: map[string]string{"HTTP_BIND_ADDRESS": "fe80::1%en0"}, wantErr: true},
		{name: "invalid port", environment: map[string]string{"HTTP_PORT": "0"}, wantErr: true},
		{name: "out of range port", environment: map[string]string{"HTTP_PORT": "65536"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config, err := runtimeConfigFromEnv(func(name string) string { return test.environment[name] })
			if (err != nil) != test.wantErr {
				t.Fatalf("runtimeConfigFromEnv() error = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if got := config.listenerAddress(); got != test.wantAddress {
				t.Errorf("listenerAddress() = %q, want %q", got, test.wantAddress)
			}
			if got := config.healthURL(); got != test.wantHealth {
				t.Errorf("healthURL() = %q, want %q", got, test.wantHealth)
			}
		})
	}
}

func TestCheckHealth(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "ready", status: http.StatusOK},
		{name: "not ready", status: http.StatusServiceUnavailable, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.status)
			}))
			defer server.Close()
			err := checkHealth(context.Background(), server.URL)
			if (err != nil) != test.wantErr {
				t.Errorf("checkHealth() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}
