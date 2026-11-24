package version

import "testing"

// TestUserAgent: the product alone until a subcommand is set, then the product and the subcommand, so the logs of
// what Detective queries tell a backtest from the live loop.
func TestUserAgent(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old; command.Store(nil) })
	Version = "v1.2.3"
	if got := UserAgent(); got != "detective/v1.2.3" {
		t.Errorf("without a subcommand: %q", got)
	}
	SetCommand("backtest")
	if got, p := UserAgent(), Product(); got != "detective/v1.2.3 backtest" || p != "detective/v1.2.3" {
		t.Errorf("with backtest: %q, product %q", got, p)
	}
}
