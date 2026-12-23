package config

import (
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func TestStartPolicy_required_tanpaPeringatan(t *testing.T) {
	policy := StartPolicy{Mode: EncryptionRequired, Profile: "high", Listen: "0.0.0.0:5432"}
	if warnings, err := policy.Validate(); err != nil || len(warnings) != 0 {
		t.Fatalf("required harus lulus tanpa peringatan: warnings=%v err=%v", warnings, err)
	}
}

func TestStartPolicy_disabled_ditolakProfilHighDanNonLoopback(t *testing.T) {
	cases := []StartPolicy{
		{Mode: EncryptionDisabled, Profile: "high", Listen: "127.0.0.1:5432"},
		{Mode: EncryptionDisabled, Profile: "standard", Listen: "0.0.0.0:5432"},
		{Mode: EncryptionDisabled, Profile: "standard", Listen: ":5432"},
		{Mode: EncryptionDisabled, Profile: "standard", Listen: "192.168.1.10:5432"},
	}
	for _, p := range cases {
		if _, err := p.Validate(); !errs.Is(err, "IC7002") {
			t.Fatalf("policy %+v harus ditolak IC7002, dapat %v", p, err)
		}
	}
}

func TestStartPolicy_disabled_loopbackMemberiPeringatan(t *testing.T) {
	for _, listen := range []string{"", "127.0.0.1:5432", "localhost:5432", "[::1]:5432"} {
		policy := StartPolicy{Mode: EncryptionDisabled, Profile: "standard", Listen: listen}
		warnings, err := policy.Validate()
		if err != nil {
			t.Fatalf("listen %q harus boleh: %v", listen, err)
		}
		if len(warnings) == 0 {
			t.Fatalf("mode disabled harus memberi peringatan untuk listen %q", listen)
		}
	}
}

func TestStartPolicy_modeAsing_ditolak(t *testing.T) {
	if _, err := (StartPolicy{Mode: "magic"}).Validate(); !errs.Is(err, "IC2004") {
		t.Fatalf("mode asing harus IC2004, dapat %v", err)
	}
}
