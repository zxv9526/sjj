package main

import (
	"context"
	"strings"
	"testing"
)

func TestClassifyDual(t *testing.T) {
	good := map[string]any{"RAM_GB": 16.0, "SystemDriveFreeGB": 200.0,
		"UEFI": "UEFI", "BitLocker": []string{"C: Off FullyDecrypted"}}
	if a := classifyDual(good); a.Recommendation != "dual" {
		t.Fatalf("good should dual: %+v", a)
	}
	for name, mut := range map[string]func(map[string]any){
		"low ram":  func(m map[string]any) { m["RAM_GB"] = 4.0 },
		"low free": func(m map[string]any) { m["SystemDriveFreeGB"] = 30.0 },
		"legacy":   func(m map[string]any) { m["UEFI"] = "LegacyBIOS" },
		"bl on":    func(m map[string]any) { m["BitLocker"] = []string{"C: On FullyEncrypted"} },
		"bl unk":   func(m map[string]any) { m["BitLocker"] = []string{"unknown"} },
		"bl none":  func(m map[string]any) { delete(m, "BitLocker") },
	} {
		m := map[string]any{}
		for k, v := range good {
			m[k] = v
		}
		mut(m)
		if a := classifyDual(m); a.Recommendation != "debian-only" || len(a.Reasons) == 0 {
			t.Fatalf("%s should debian-only with reason: %+v", name, a)
		}
	}
}

func TestFindBootEntries(t *testing.T) {
	old := runBootCmd
	defer func() { runBootCmd = old }()
	runBootCmd = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "bcdedit" {
			return "identifier              {bootmgr}\ndescription             Windows Boot Manager\n\nidentifier              {11111111-2222-3333-4444-555555555555}\ndescription             Debian\n", nil
		}
		return "BootCurrent: 0001\nBoot0001* debian\nBoot0002* Windows Boot Manager\n", nil
	}
	g, err := findDebianBootGUID(context.Background())
	if err != nil || !strings.Contains(g, "11111111") {
		t.Fatalf("guid=%s err=%v", g, err)
	}
	n, err := findWindowsBootNum(context.Background())
	if err != nil || n != "0002" {
		t.Fatalf("num=%s err=%v", n, err)
	}
	runBootCmd = func(ctx context.Context, name string, args ...string) (string, error) {
		return "nothing here", nil
	}
	if _, err := findDebianBootGUID(context.Background()); err == nil {
		t.Fatal("missing debian entry must fail closed")
	}
	if _, err := findWindowsBootNum(context.Background()); err == nil {
		t.Fatal("missing windows entry must fail closed")
	}
}

func TestSwitchPlanValid(t *testing.T) {
	for _, target := range []string{"debian", "windows"} {
		p := buildSwitchPlan(target, true, "0002")
		if err := p.validate(); err != nil {
			t.Fatal(err)
		}
		if !p.Reversible || p.Device != "system:"+target {
			t.Fatalf("bad plan %+v", p)
		}
	}
	if buildSwitchPlan("debian", true, "{11111111-2222-3333-4444-555555555555}").planID() == buildSwitchPlan("windows", true, "0002").planID() {
		t.Fatal("different targets must have different plan_id")
	}
}
