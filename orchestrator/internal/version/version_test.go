package version

import "testing"

func TestWindow(t *testing.T) {
	for v, ok := range map[int]bool{0: true, 1: true, 2: true, 3: false} {
		if _, err := CheckConfig("job", v); (err == nil) != ok {
			t.Errorf("config %d: %v", v, err)
		}
	}
	if _, err := CheckProtocol(1); err != nil {
		t.Fatal(err)
	}
	if Negotiate(1) != 1 || Negotiate(2) != 2 || Negotiate(3) != 2 || Negotiate(0) != 1 {
		t.Fatal("negotiate takes the lower protocol")
	}
	for r, want := range map[string]Compat{"0.3.0": Same, "0.3.7": Same, "v0.2.3": Previous, "0.4.0": Next, "0.1.9": Unsupported, "1.0.0": Unsupported, "": Unknown} {
		if got := CompareRelease(r); got != want {
			t.Errorf("%q: %s want %s", r, got, want)
		}
	}
	for s, want := range map[int]string{2: "upgrade", 3: "ok", 4: "ok", 5: "err", 1: "err", 0: "err"} {
		up, err := CheckSchema(s)
		got := "ok"
		if err != nil {
			got = "err"
		} else if up {
			got = "upgrade"
		}
		if got != want {
			t.Errorf("schema %d: %s want %s", s, got, want)
		}
	}
	// Across a major boundary: 1.0 accepts the last 0.x minor.
	old := Release
	Release = "1.0.0"
	defer func() { Release = old }()
	if CompareRelease("0.9.4") != Previous || Current().Supports != "0.x (last minor) - 1.0.x" {
		t.Fatalf("major boundary: %s %s", CompareRelease("0.9.4"), Current().Supports)
	}
}
