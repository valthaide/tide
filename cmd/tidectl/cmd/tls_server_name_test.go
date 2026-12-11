package cmd

import (
	"net/http"
	"testing"

	"github.com/valthaide/tide/internal/envcompat"
)

func clientTLSServerName(c *APIClient) string {
	transport, ok := c.Client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		return ""
	}
	return transport.TLSClientConfig.ServerName
}

func setTLSServerNameFlag(t *testing.T, value string) {
	t.Helper()
	flag := rootCmd.PersistentFlags().Lookup("tls-server-name")
	if flag == nil {
		t.Fatal("tls-server-name flag is not registered")
	}
	old := flag.Value.String()
	oldChanged := flag.Changed
	if err := flag.Value.Set(value); err != nil {
		t.Fatal(err)
	}
	flag.Changed = value != ""
	t.Cleanup(func() {
		_ = flag.Value.Set(old)
		flag.Changed = oldChanged
	})
}

func TestTLSServerNameFlag(t *testing.T) {
	envcompat.ResetForTest()
	t.Cleanup(envcompat.ResetForTest)
	setTLSServerNameFlag(t, "mon.example.com")

	if got := clientTLSServerName(NewClient()); got != "mon.example.com" {
		t.Fatalf("server name=%q", got)
	}
}

func TestTLSServerNameEnv(t *testing.T) {
	envcompat.ResetForTest()
	t.Cleanup(envcompat.ResetForTest)
	initConfig()
	t.Setenv("TIDE_TLS_SERVER_NAME", "mon.example.com")

	if got := clientTLSServerName(NewClient()); got != "mon.example.com" {
		t.Fatalf("server name=%q", got)
	}
}

func TestTLSServerNameEmptyByDefault(t *testing.T) {
	envcompat.ResetForTest()
	t.Cleanup(envcompat.ResetForTest)
	setTLSServerNameFlag(t, "")

	if got := clientTLSServerName(NewClient()); got != "" {
		t.Fatalf("server name=%q, want empty", got)
	}
}
