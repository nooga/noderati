package memguard

import (
	"runtime"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		bad  bool
	}{
		{"4096", 4096 << 20, false},
		{"512MB", 512 << 20, false},
		{"2GiB", 2 << 30, false},
		{" 1.5g ", 3 << 29, false},
		{"64k", 64 << 10, false},
		{"0", 0, false},
		{"off", 0, false},
		{"Unlimited", 0, false},
		{"", 0, true},
		{"-1", 0, true},
		{"lots", 0, true},
	}
	for _, c := range cases {
		got, err := ParseSize(c.in)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d (bad=%v)", c.in, got, err, c.want, c.bad)
		}
	}
}

func TestResolvePrecedence(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == EnvVar {
				return v
			}
			return ""
		}
	}
	cases := []struct {
		name       string
		argv       []string
		env        string
		want       int64
		wantSource string
		wantErr    bool
	}{
		{"default", nil, "", DefaultLimit, "default", false},
		{"env", nil, "2GiB", 2 << 30, EnvVar, false},
		{"env off", nil, "off", 0, EnvVar, false},
		{"flag", []string{"--max-old-space-size=1024"}, "", 1 << 30, "--max-old-space-size", false},
		{"flag beats env", []string{"--max-old-space-size=1024"}, "8GiB", 1 << 30, "--max-old-space-size", false},
		{"last flag wins", []string{"--max-old-space-size=1024", "--max-old-space-size=2048"}, "", 2 << 30, "--max-old-space-size", false},
		{"flag zero is the default", []string{"--max-old-space-size=0"}, "", DefaultLimit, "default", false},
		{"small flag is raised to the floor", []string{"--max-old-space-size=16"}, "", FlagFloor, "--max-old-space-size", false},
		{"bad flag", []string{"--max-old-space-size=lots"}, "", DefaultLimit, "default", true},
		{"bad env", nil, "lots", DefaultLimit, "default", true},
	}
	for _, c := range cases {
		got, src, err := Resolve(c.argv, env(c.env))
		if got != c.want || src != c.wantSource || (err != nil) != c.wantErr {
			t.Errorf("%s: Resolve = %d, %q, %v; want %d, %q, err=%v", c.name, got, src, err, c.want, c.wantSource, c.wantErr)
		}
	}
}

// TestStartFiresOnLiveHeap holds more live memory than a small limit and
// expects the guard to report it; the 48 MiB limit keeps the test's own
// allocation to ~100 MiB.
func TestStartFiresOnLiveHeap(t *testing.T) {
	fired := make(chan Usage, 1)
	stop := Start(48<<20, 5*time.Millisecond, func(u Usage) {
		select {
		case fired <- u:
		default:
		}
	})
	defer stop()

	hold := make([][]byte, 0, 16)
	for i := 0; i < 16; i++ {
		b := make([]byte, 6<<20)
		for j := 0; j < len(b); j += 4096 {
			b[j] = 1 // touch the pages: the heap is what counts, but be honest about it
		}
		hold = append(hold, b)
	}
	select {
	case u := <-fired:
		if u.Limit != 48<<20 || max(u.Live, u.InUse) <= u.Limit {
			t.Fatalf("fired with %+v, want a heap over the limit", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("guard did not fire with %d MiB live and a 48 MiB limit", len(hold)*6)
	}
	runtime.KeepAlive(hold)
}

// TestStartQuietBelowLimit churns garbage well past the limit's worth of
// total allocation but keeps the live heap small: the guard must not fire.
func TestStartQuietBelowLimit(t *testing.T) {
	var fired bool
	stop := Start(128<<20, 2*time.Millisecond, func(Usage) { fired = true })
	var sink []byte
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		sink = make([]byte, 4<<20) // garbage right away
	}
	runtime.KeepAlive(sink)
	stop()
	time.Sleep(20 * time.Millisecond)
	if fired {
		t.Fatal("guard fired on garbage, not live data")
	}
}

func TestStartZeroDisables(t *testing.T) {
	Start(0, time.Millisecond, func(Usage) { t.Error("fired with no limit") })()
}
