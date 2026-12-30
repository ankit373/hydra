// SPDX-License-Identifier: MIT

package config_test

import (
	"net/netip"
	"os"
	"reflect"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/testutil"
)

func TestLoad_ReadsEgressLocalHosts(t *testing.T) {
	testutil.NewSandbox(t)
	body := "[egress]\nlocal_hosts = [\"192.168.1.20\", \"10.0.0.0/8\", \"fd12::5\", \"::ffff:10.1.1.1\"]\n"
	if err := os.WriteFile(config.Path(), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	got, err := cfg.Egress.LocalPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("192.168.1.20/32"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("fd12::5/128"),
		netip.MustParsePrefix("10.1.1.1/32"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("LocalPrefixes() = %v, want %v", got, want)
	}
}

// A name would need DNS, which the gate never uses, so it is refused loudly.
func TestEgressLocalPrefixes_RefusesNamesAndJunk(t *testing.T) {
	for _, h := range []string{"gpu-box.lan", "localhost", "10.0.0.1:11434", "fe80::1%en0", ""} {
		e := config.Egress{LocalHosts: []string{h}}
		if _, err := e.LocalPrefixes(); err == nil {
			t.Errorf("LocalPrefixes(%q) gave no error", h)
		}
	}
}
