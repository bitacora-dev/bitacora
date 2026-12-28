package systemd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"

	"github.com/godbus/dbus/v5"
	"strconv"
	"strings"
	"testing"
)

// allowedBusLiterals is the closed list of D-Bus names the production code
// may contain (ADR-0031, ADR-0012). Adding an entry here is a product
// decision that needs an ADR, not a test fix: the collector must stay unable
// to start, stop, reload, kill, reset or modify anything.
var allowedBusLiterals = map[string]bool{
	"org.freedesktop.systemd1":                             true, // bus name
	"/org/freedesktop/systemd1":                            true, // manager object
	"org.freedesktop.systemd1.Manager.ListUnitsByPatterns": true, // read: list units
	"org.freedesktop.DBus.Properties.GetAll":               true, // read: properties
	"org.freedesktop.systemd1.Unit":                        true, // interface argument to GetAll
	"org.freedesktop.systemd1.Timer":                       true, // interface argument to GetAll
	"org.freedesktop.systemd1.Service":                     true, // interface argument to GetAll
}

// allowedCallMethods are the only constants a bus call may name.
var allowedCallMethods = map[string]bool{
	"methodListUnitsByPatterns": true,
	"methodGetAll":              true,
}

// forbiddenNames are systemd Manager/Unit/Service methods and generic D-Bus
// calls that change state. Not one may appear in the package, as a string or
// as an identifier: they are listed so that even a careless refactor that
// goes around the constants above is caught.
var forbiddenNames = []string{
	"StartUnit", "StartUnitReplace", "StartUnitWithFlags", "StopUnit", "ReloadUnit",
	"RestartUnit", "TryRestartUnit", "ReloadOrRestartUnit", "ReloadOrTryRestartUnit",
	"EnqueueUnitJob", "KillUnit", "QueueSignalUnit", "CleanUnit", "FreezeUnit", "ThawUnit",
	"ResetFailedUnit", "ResetFailed", "SetUnitProperties", "BindMountUnit", "MountImageUnit",
	"RefUnit", "UnrefUnit", "StartTransientUnit", "AttachProcessesToUnit", "AbandonScope",
	"CancelJob", "ClearJobs", "Subscribe", "Unsubscribe", "Reload", "Reexecute", "Exit",
	"Reboot", "SoftReboot", "PowerOff", "Halt", "KExec", "SwitchRoot", "SetEnvironment",
	"UnsetEnvironment", "UnsetAndSetEnvironment", "EnableUnitFiles", "DisableUnitFiles",
	"EnableUnitFilesWithFlags", "DisableUnitFilesWithFlags", "ReenableUnitFiles",
	"LinkUnitFiles", "PresetUnitFiles", "PresetUnitFilesWithMode", "MaskUnitFiles",
	"UnmaskUnitFiles", "RevertUnitFiles", "SetDefaultTarget", "PresetAllUnitFiles",
	"AddDependencyUnitFiles", "SetExitCode", "SetShowStatus",
	"Properties.Set", "SetProperty", "StoreProperty",
}

// productionFiles parses every non-test Go file of this package.
func productionFiles(t *testing.T) map[string]*ast.File {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", p, err)
		}
		files[p] = f
	}
	if len(files) == 0 {
		t.Fatal("no production files found")
	}
	return files
}

func TestReadOnly_OnlyAllowlistedBusNames(t *testing.T) {
	for name, f := range productionFiles(t) {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: unquoting %s: %v", name, lit.Value, err)
			}
			if strings.Contains(s, "freedesktop") && !allowedBusLiterals[s] {
				t.Errorf("%s: D-Bus name %q is not in the read-only allowlist (ADR-0012, ADR-0031)", name, s)
			}
			return true
		})
	}
}

func TestReadOnly_NoMutatingMethodNameAnywhere(t *testing.T) {
	paths, _ := filepath.Glob("*.go")
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range forbiddenNames {
			if containsWord(string(src), name) {
				t.Errorf("%s mentions %q: the systemd collector is read-only (ADR-0012)", p, name)
			}
		}
	}
}

// containsWord reports whether name appears in src not as part of a longer
// identifier ("Reload" must not match "ReloadState", but must match
// ".Reload" or "\"Reload\"").
func containsWord(src, name string) bool {
	isIdent := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	for i := 0; ; {
		j := strings.Index(src[i:], name)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(name)
		if (start == 0 || !isIdent(src[start-1])) && (end == len(src) || !isIdent(src[end])) {
			return true
		}
		i = start + 1
	}
}

// Every bus call goes through Call/CallWithContext/Go/GoWithContext with a
// method argument that is one of the allowlisted constants — never a
// variable, a concatenation or a literal.
func TestReadOnly_EveryBusCallNamesAnAllowlistedMethod(t *testing.T) {
	calls := 0
	for name, f := range productionFiles(t) {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			methodArg := -1
			switch sel.Sel.Name {
			case "Call", "Go":
				methodArg = 0
			case "CallWithContext", "GoWithContext":
				methodArg = 1
			default:
				return true
			}
			calls++
			if len(call.Args) <= methodArg {
				t.Errorf("%s: bus call with no method argument", name)
				return true
			}
			id, ok := call.Args[methodArg].(*ast.Ident)
			if !ok || !allowedCallMethods[id.Name] {
				t.Errorf("%s: bus call names %s, which is not an allowlisted read method", name, exprString(call.Args[methodArg]))
			}
			return true
		})
	}
	if calls != len(allowedCallMethods) {
		t.Errorf("found %d bus calls, want exactly %d (one per allowlisted method)", calls, len(allowedCallMethods))
	}
}

// The go-systemd dbus wrapper exposes StartUnit and friends one method call
// away; the package talks to godbus directly so that surface is not even
// importable here. os/exec is ADR-0012's line, enforced repo-wide by
// scripts/ci/check-no-exec.sh and restated here for this package.
func TestReadOnly_NoMutatingClientImported(t *testing.T) {
	for name, f := range productionFiles(t) {
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			switch path {
			case "github.com/coreos/go-systemd/v22/dbus", "os/exec":
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}

func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.BasicLit:
		return v.Value
	default:
		return "a non-constant expression"
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

// The godbus API surface is deliberately closed. Adding a client primitive
// requires review even when its method name is assembled at runtime.
func godbusSurfaceViolations(f *ast.File) []string {
	allowed := map[string]bool{"NewConn": true, "Conn": true, "ObjectPath": true, "Variant": true}
	permitted := map[string]bool{"Auth": true, "Hello": true, "Close": true, "Object": true, "CallWithContext": true, "Context": true, "Path": true}
	restricted := map[string]bool{}
	for _, typ := range []reflect.Type{reflect.TypeOf((*dbus.Conn)(nil)), reflect.TypeOf((*dbus.BusObject)(nil)).Elem()} {
		for i := 0; i < typ.NumMethod(); i++ {
			name := typ.Method(i).Name
			if !permitted[name] {
				restricted[name] = true
			}
		}
	}
	var violations []string
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		stack = append(stack, n)
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, isID := sel.X.(*ast.Ident)
		if isID && id.Name == "dbus" && !allowed[sel.Sel.Name] {
			violations = append(violations, "godbus identifier "+sel.Sel.Name+" is not allowlisted")
		}
		if sel.Sel.Name == "CallWithContext" {
			call, direct := parent.(*ast.CallExpr)
			if !direct || call.Fun != sel {
				violations = append(violations, "bus call method must be invoked directly")
			}
		}
		if restricted[sel.Sel.Name] || sel.Sel.Name == "Emit" {
			// These selectors refer to the package's hash/file writers and job field.
			if isID && ((sel.Sel.Name == "Write" && (id.Name == "h" || id.Name == "tmp")) || (sel.Sel.Name == "Signal" && (id.Name == "syscall" || id.Name == "job"))) {
				return true
			}
			violations = append(violations, "godbus method "+sel.Sel.Name+" is not allowlisted")
		}
		return true
	})
	return violations
}

func TestReadOnly_GodbusSurface(t *testing.T) {
	for name, f := range productionFiles(t) {
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if path == "github.com/godbus/dbus/v5" && (name != "bus.go" || imp.Name != nil) {
				t.Errorf("%s: godbus must be imported without alias only in bus.go", name)
			}
		}
		for _, violation := range godbusSurfaceViolations(f) {
			t.Errorf("%s: %s", name, violation)
		}
	}
}

func TestReadOnly_GodbusSurfaceRejectsMethodValues(t *testing.T) {
	cases := []struct{ name, src string }{
		{"raw send", `package systemd; func f(b *dbusBus) { send := b.conn.Send; send(nil, nil) }`},
		{"raw emit", `package systemd; func f(b *dbusBus) { emit := b.conn.Emit; _ = emit }`},
		{"indirect call", `package systemd; func f(obj any) { call := obj.CallWithContext; call(nil, string([]byte{1}), 0) }`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "probe.go", tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := godbusSurfaceViolations(f); len(got) == 0 {
				t.Fatal("guard accepted a bus method value")
			}
		})
	}
}
