package golang

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
)

const testPackagePURL = "pkg:golang/example.com/mod"

var evaluatedAt = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func testCooldown() *cooldown.Config { return &cooldown.Config{Default: "3d"} }

func TestParseInfo(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       Info
		wantErr    bool
	}{
		{"version and time", `{"Version":"v1.2.0","Time":"2026-11-20T08:30:00Z"}`, Info{"v1.2.0", time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)}, false},
		{"origin ignored", `{"Version":"v1.2.0","Time":"2026-11-20T08:30:00Z","Origin":{"VCS":"git"}}`, Info{"v1.2.0", time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)}, false},
		{"no time", `{"Version":"v1.2.0"}`, Info{Version: "v1.2.0"}, false},
		{"not JSON", `nope`, Info{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInfo([]byte(tc.body))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got.Version != tc.want.Version || !got.Time.Equal(tc.want.Time) {
				t.Errorf("ParseInfo = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestListVersions(t *testing.T) {
	got := ListVersions([]byte("v1.0.0\n\n  v1.1.0 \r\nv1.2.0-rc.1"))
	if want := []string{"v1.0.0", "v1.1.0", "v1.2.0-rc.1"}; !slices.Equal(got, want) {
		t.Errorf("ListVersions = %q, want %q", got, want)
	}
	if got := ListVersions(nil); len(got) != 0 {
		t.Errorf("ListVersions(nil) = %q", got)
	}
}

func TestFormatList(t *testing.T) {
	if got := string(FormatList([]string{"v1.0.0", "v1.1.0"})); got != "v1.0.0\nv1.1.0\n" {
		t.Errorf("FormatList = %q", got)
	}
	if got := FormatList(nil); len(got) != 0 {
		t.Errorf("FormatList(nil) = %q, want nothing", got)
	}
}

// timesOf returns a PublishTime that answers from times and records the
// versions it was asked for.
func timesOf(times map[string]time.Time) (func(context.Context, string) (time.Time, error), func() []string) {
	var mu sync.Mutex
	var asked []string
	lookup := func(_ context.Context, version string) (time.Time, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, version)
		return times[version], nil
	}
	return lookup, func() []string {
		mu.Lock()
		defer mu.Unlock()
		slices.Sort(asked)
		return asked
	}
}

func TestFilterList(t *testing.T) {
	old, recent := evaluatedAt.Add(-30*24*time.Hour), evaluatedAt.Add(-time.Hour)
	list := []byte("v1.1.0\nv1.0.0\nv1.3.0\nv1.2.0\n")
	lookup, asked := timesOf(map[string]time.Time{"v1.0.0": old, "v1.1.0": recent, "v1.2.0": old, "v1.3.0": recent})

	withheld := map[string]time.Time{}
	var order []string
	got, err := FilterList(context.Background(), testPackagePURL, list, CooldownOptions{
		Cooldown:    testCooldown(),
		EvaluatedAt: evaluatedAt,
		PublishTime: lookup,
		OnWithheld: func(version string, published time.Time) {
			withheld[version] = published
			order = append(order, version)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"v1.0.0", "v1.2.0"}; !slices.Equal(got, want) {
		t.Errorf("allowed = %q, want %q (upstream order)", got, want)
	}
	if want := []string{"v1.1.0", "v1.3.0"}; !slices.Equal(order, want) {
		t.Errorf("withheld order = %q, want %q", order, want)
	}
	if !withheld["v1.1.0"].Equal(recent) {
		t.Errorf("withheld time = %v, want %v", withheld["v1.1.0"], recent)
	}
	if want := []string{"v1.0.0", "v1.1.0", "v1.2.0", "v1.3.0"}; !slices.Equal(asked(), want) {
		t.Errorf("times asked for %q, want %q", asked(), want)
	}
}

func TestFilterListUsesEvaluatedAt(t *testing.T) {
	published := evaluatedAt.Add(-24 * time.Hour)
	lookup, _ := timesOf(map[string]time.Time{"v1.0.0": published})
	for _, tc := range []struct {
		at   time.Time
		want int
	}{
		{evaluatedAt, 0},
		{evaluatedAt.Add(7 * 24 * time.Hour), 1},
	} {
		got, err := FilterList(context.Background(), testPackagePURL, []byte("v1.0.0\n"), CooldownOptions{
			Cooldown: testCooldown(), EvaluatedAt: tc.at, PublishTime: lookup,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != tc.want {
			t.Errorf("at %v: allowed = %q, want %d", tc.at, got, tc.want)
		}
	}
}

func TestFilterListLetsThroughVersionsWithoutTime(t *testing.T) {
	lookup, _ := timesOf(nil)
	got, err := FilterList(context.Background(), testPackagePURL, []byte("v1.0.0\n"), CooldownOptions{
		Cooldown: testCooldown(), EvaluatedAt: evaluatedAt, PublishTime: lookup,
		OnWithheld: func(string, time.Time) { t.Error("a version without a time was withheld") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"v1.0.0"}) {
		t.Errorf("allowed = %q", got)
	}
}

func TestFilterListWithoutPolicy(t *testing.T) {
	list := []byte("v1.0.0\nv1.1.0\n")
	fail := func(context.Context, string) (time.Time, error) {
		t.Error("PublishTime called without an enabled policy")
		return time.Time{}, nil
	}
	for name, policy := range map[string]CooldownPolicy{"nil": nil, "disabled": &cooldown.Config{}} {
		got, err := FilterList(context.Background(), testPackagePURL, list, CooldownOptions{Cooldown: policy, EvaluatedAt: evaluatedAt, PublishTime: fail})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(got, []string{"v1.0.0", "v1.1.0"}) {
			t.Errorf("%s: allowed = %q", name, got)
		}
	}
}

func TestFilterListFailsWhenATimeCannotBeRead(t *testing.T) {
	boom := errors.New("upstream down")
	_, err := FilterList(context.Background(), testPackagePURL, []byte("v1.0.0\nv1.1.0\n"), CooldownOptions{
		Cooldown: testCooldown(), EvaluatedAt: evaluatedAt,
		PublishTime: func(_ context.Context, version string) (time.Time, error) {
			if version == "v1.1.0" {
				return time.Time{}, boom
			}
			return evaluatedAt.Add(-30 * 24 * time.Hour), nil
		},
		OnWithheld: func(string, time.Time) { t.Error("OnWithheld called for a failed filter") },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if want := "reading time of v1.1.0: upstream down"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
}

func TestFilterListFailsWithoutPublishTime(t *testing.T) {
	got, err := FilterList(context.Background(), testPackagePURL, []byte("v1.0.0\n"), CooldownOptions{
		Cooldown: testCooldown(), EvaluatedAt: evaluatedAt,
	})
	if err == nil {
		t.Fatalf("allowed = %q, want an error", got)
	}
}

func TestFilterListBoundsLookups(t *testing.T) {
	var versions []string
	for i := range 40 {
		versions = append(versions, "v1."+string(rune('0'+i/10))+string(rune('0'+i%10))+".0")
	}
	var mu sync.Mutex
	running, peak := 0, 0
	_, err := FilterList(context.Background(), testPackagePURL, FormatList(versions), CooldownOptions{
		Cooldown: testCooldown(), EvaluatedAt: evaluatedAt,
		PublishTime: func(context.Context, string) (time.Time, error) {
			mu.Lock()
			running++
			peak = max(peak, running)
			mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
			return time.Time{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if peak > InfoFetchLimit {
		t.Errorf("%d lookups ran at once, limit is %d", peak, InfoFetchLimit)
	}
	if peak < 2 {
		t.Errorf("lookups ran one at a time")
	}
}

func TestAllowed(t *testing.T) {
	o := CooldownOptions{Cooldown: testCooldown(), EvaluatedAt: evaluatedAt}
	if !o.allowed(testPackagePURL, time.Time{}) {
		t.Error("a version without a time is not allowed")
	}
	if o.allowed(testPackagePURL, evaluatedAt.Add(-time.Hour)) {
		t.Error("a version published an hour ago is allowed")
	}
	if !o.allowed(testPackagePURL, evaluatedAt.Add(-4*24*time.Hour)) {
		t.Error("a version published four days ago is not allowed")
	}
	if !(CooldownOptions{}).allowed(testPackagePURL, evaluatedAt) {
		t.Error("without a policy a version is not allowed")
	}
}

func TestNewest(t *testing.T) {
	tests := []struct {
		versions []string
		want     string
	}{
		{[]string{"v1.0.0", "v1.10.0", "v1.9.0", "v2.0.0-rc.1"}, "v1.10.0"},
		{[]string{"v1.0.0-alpha", "v1.0.0-beta"}, "v1.0.0-beta"},
		{[]string{"v2.0.0+incompatible", "v1.5.0"}, "v2.0.0+incompatible"},
		{[]string{"main", "v1.0.0"}, "v1.0.0"},
		{nil, ""},
	}
	for _, tt := range tests {
		if got := Newest(tt.versions); got != tt.want {
			t.Errorf("Newest(%v) = %q, want %q", tt.versions, got, tt.want)
		}
	}
}

func TestFilterListKeepsExemptVersions(t *testing.T) {
	old, recent := evaluatedAt.Add(-30*24*time.Hour), evaluatedAt.Add(-time.Hour)
	list := []byte("v1.0.0\nv1.1.0\nv1.2.0\n")
	lookup, asked := timesOf(map[string]time.Time{"v1.0.0": old, "v1.1.0": recent, "v1.2.0": recent})
	got, err := FilterList(context.Background(), testPackagePURL, list, CooldownOptions{
		Cooldown:    testCooldown(),
		EvaluatedAt: evaluatedAt,
		PublishTime: lookup,
		Exempt:      func(version string) bool { return version == "v1.2.0" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"v1.0.0", "v1.2.0"}; !slices.Equal(got, want) {
		t.Errorf("allowed = %q, want %q", got, want)
	}
	if want := []string{"v1.0.0", "v1.1.0"}; !slices.Equal(asked(), want) {
		t.Errorf("times asked for %q, want %q: none for the exempt version", asked(), want)
	}
}
