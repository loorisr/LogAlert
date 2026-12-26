package rx

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPythonSyntax(t *testing.T) {
	for _, c := range []struct {
		pattern, input string
		ignoreCase     bool
		want           bool
	}{
		{`(?P<ip>\d+)`, "ip 12", false, true},
		{`Error`, "error", false, false},
		{`Error`, "error", true, true},
		{`^(?!.*health).*error`, "error on db", false, true},
		{`^(?!.*health).*error`, "health error", false, false},
		{`(?<=user=)\w+`, "user=bob", false, true},
		{`(?<=USER=)\w+`, "user=bob", true, true},
		{`(?P<q>['"]).*?(?P=q)`, `say "hi"`, false, true},
		{`error\Z`, "an error", false, true},
		{`a++b`, "aaab", false, true},
		{`login.*failed`, "login\nfailed", false, false},
	} {
		re, err := Compile(c.pattern, c.ignoreCase)
		if err != nil {
			t.Errorf("%s: %v", c.pattern, err)
			continue
		}
		if got := re.Match(c.input); got != c.want {
			t.Errorf("%s ~ %q = %v", c.pattern, c.input, got)
		}
	}
	if _, err := Compile(`(`, false); err == nil {
		t.Error("unbalanced pattern accepted")
	}
}

func TestGroups(t *testing.T) {
	want := map[string]any{"user": "bob", "ip": nil}
	// The second pattern needs the backtracking engine.
	for _, p := range []string{`user (?P<user>\w+)( from (?P<ip>\S+))?`, `(?=user)user (?P<user>\w+)( from (?P<ip>\S+))?`} {
		re, err := Compile(p, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := re.Groups("x user bob"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v", p, got)
		}
		if got := re.Groups("nothing"); len(got) != 0 {
			t.Errorf("%s: got %v", p, got)
		}
	}
}

func TestCatastrophicPatternIsStopped(t *testing.T) {
	re, err := Compile(`(?=a)(a+)+$`, false)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if re.Match(strings.Repeat("a", 40) + "!") {
		t.Error("should not match")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}
