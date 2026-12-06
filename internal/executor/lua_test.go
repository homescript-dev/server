package executor

import (
	"path/filepath"
	"reflect"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

func evalTable(t *testing.T, code string) lua.LValue {
	t.Helper()
	L := lua.NewState()
	t.Cleanup(L.Close)
	if err := L.DoString("v = " + code); err != nil {
		t.Fatal(err)
	}
	return L.GetGlobal("v")
}

func TestFromLuaValue(t *testing.T) {
	e := &Executor{}
	cases := []struct {
		code string
		want interface{}
	}{
		{"nil", nil},
		{"{1, 2, 3}", []interface{}{1.0, 2.0, 3.0}},
		{`{a = 1}`, map[string]interface{}{"a": 1.0}},
		// key 0 used to panic (index -1)
		{`{[0] = "a", [1] = "b"}`, map[string]interface{}{"0": "a", "1": "b"}},
		// mixed tables used to drop string keys
		{`{1, x = "y"}`, map[string]interface{}{"1": 1.0, "x": "y"}},
		// sparse huge index used to allocate a huge slice
		{`{[1000000000] = true}`, map[string]interface{}{"1000000000": true}},
	}
	for _, c := range cases {
		got := e.fromLuaValue(evalTable(t, c.code))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.code, got, c.want)
		}
	}
}

func TestSafeJoin(t *testing.T) {
	base := filepath.Join("cfg", "events", "device")
	if _, ok := safeJoin(base, "frigate/cam", "actions", "on.lua"); !ok {
		t.Error("valid nested device id rejected")
	}
	if _, ok := safeJoin(base, "../../../etc", "actions", "x.lua"); ok {
		t.Error("path traversal accepted")
	}
}
