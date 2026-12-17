// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2021 Datadog, Inc.

package gostackparse

import (
	"bytes"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "update golden files")

// TestParse_GoldenFiles verifies the output of the parser for a set of input
// files in the test-fixtures. If you want to test a new behavior or bug fix,
// this is the best place to do it.
func TestParse_GoldenFiles(t *testing.T) {
	inputs, err := filepath.Glob(filepath.Join("test-fixtures", "*.txt"))
	require.NoError(t, err)
	for _, input := range inputs {
		inputData, err := ioutil.ReadFile(input)
		require.NoError(t, err)

		golden := strings.TrimSuffix(input, filepath.Ext(input)) + ".golden.json"
		goroutines, errs := Parse(bytes.NewReader(inputData))
		var errS []string
		for _, err := range errs {
			errS = append(errS, err.Error())
		}
		actual, err := json.MarshalIndent(struct {
			Errors     []string
			Goroutines []*Goroutine
		}{errS, goroutines}, "", "  ")
		actual = append(actual, '\n')
		require.NoError(t, err)

		if *update {
			ioutil.WriteFile(golden, actual, 0644)
		}
		expected, _ := ioutil.ReadFile(golden)
		require.JSONEq(t, string(expected), string(actual))
	}
}

// TestParse_PropertyBased does an exhaustive property based test against all
// possible permutations of a few interesting line fragements defined below,
// making sure the parser always does the right thing and never panics. This
// test is complex and shouldn't be extended unless there is a good reason for
// doing so. It's essentially just a very agressive smoke test.
func TestParse_PropertyBased(t *testing.T) {
	seen := map[string]bool{}
	tests := fixtures.Permutations()
	for i := 0; i < tests; i++ {
		dump := fixtures.Generate(i)
		dumpS := dump.String()
		msg := fmt.Sprintf("permutation %d:\n%s", i, dumpS)

		require.False(t, seen[dumpS], msg)
		seen[dumpS] = true

		goroutines, errs := Parse(strings.NewReader(dumpS))

		wantErr := dump.header.WantErr
		for _, f := range dump.stack {
			if wantErr != "" {
				break
			} else if f.fn.WantErr != "" {
				wantErr = f.fn.WantErr
			} else if f.file.WantErr != "" {
				wantErr = f.file.WantErr
			}
		}
		if wantErr == "" {
			wantErr = dump.createdBy.fn.WantErr
		}
		if wantErr == "" && dump.createdBy.fn.WantFrame != nil {
			wantErr = dump.createdBy.file.WantErr
		}

		if wantErr != "" {
			require.NotNil(t, errs, msg)
			require.Contains(t, errs[0].Error(), wantErr, msg)
			require.Equal(t, 0, len(goroutines), msg)
			continue
		}

		require.Nil(t, errs, msg)

		require.Equal(t, 1, len(goroutines), msg)
		g := goroutines[0]
		require.Equal(t, dump.header.WantG.ID, g.ID, msg)
		require.Equal(t, dump.header.WantG.State, g.State, msg)
		require.Equal(t, dump.header.WantG.Wait, g.Wait, msg)
		require.Equal(t, dump.header.WantG.LockedToThread, g.LockedToThread, msg)

		require.Equal(t, len(dump.stack), len(g.Stack), msg)
		for i, dumpFrame := range dump.stack {
			gFrame := g.Stack[i]
			require.Equal(t, dumpFrame.fn.WantFrame.Func, gFrame.Func, msg)
			require.Equal(t, dumpFrame.file.WantFrame.File, gFrame.File, msg)
			require.Equal(t, dumpFrame.file.WantFrame.Line, gFrame.Line, msg)
		}

		if dump.createdBy.fn.WantFrame == nil {
			require.Nil(t, g.CreatedBy, msg)
		} else {
			require.Equal(t, dump.createdBy.fn.WantFrame.Func, g.CreatedBy.Func, msg)
			require.Equal(t, dump.createdBy.file.WantFrame.File, g.CreatedBy.File, msg)
			require.Equal(t, dump.createdBy.file.WantFrame.Line, g.CreatedBy.Line, msg)
		}
	}
	t.Logf("executed %d tests", tests)
}

func TestParseGoroutineHeader_Malformed(t *testing.T) {
	for _, header := range []string{
		`23 [sleep labels:{"a": "b"}:`,
		`23 [sleep, synctest bubble ]:`,
	} {
		require.Nil(t, parseGoroutineHeader([]byte(header)), header)
	}
}

func TestParseGoroutineHeader_Labels(t *testing.T) {
	for _, state := range []struct {
		header string
		wait   time.Duration
		locked bool
	}{
		{"sleep", 0, false},
		{"sleep, 5 minutes", 5 * time.Minute, false},
		{"sleep, locked to thread", 0, true},
		{"sleep, 5 minutes, locked to thread", 5 * time.Minute, true},
	} {
		for _, labels := range []struct {
			name  string
			go126 string
			go127 string
		}{
			{"simple", `"handler": "checkout"`, `handler: checkout`},
			{"space", `"tenant": "acme corp"`, `tenant: "acme corp"`},
			{"brace-colon", `"key": "}:"`, `key: "}:"`},
			{"bracket", `"key": "]"`, `key: "]"`},
			{"comma", `"key": "a, b"`, `key: "a, b"`},
			{"escaped-quote", `"key": "a\"b"`, `key: "a\"b"`},
			{"bracket-brace", `"key": "] {"`, `key: "] {"`},
			{"multiple", `"a": "x", "b": "}: ], \"y\""`, `a: x, b: "}: ], \"y\""`},
		} {
			for version, header := range map[string]string{
				"go1.26": "23 [" + state.header + " labels:{" + labels.go126 + "}]:",
				"go1.27": "23 [" + state.header + "] {" + labels.go127 + "}:",
			} {
				t.Run(version+"/"+state.header+"/"+labels.name, func(t *testing.T) {
					require.Equal(t, &Goroutine{
						ID:             23,
						State:          "sleep",
						Wait:           state.wait,
						LockedToThread: state.locked,
					}, parseGoroutineHeader([]byte(header)), header)
				})
			}
		}
	}
}

func TestParseGoroutineHeader_Synctest(t *testing.T) {
	for _, state := range []struct {
		header string
		wait   time.Duration
		locked bool
	}{
		{"chan receive (durable)", 0, false},
		{"chan receive (durable), 5 minutes", 5 * time.Minute, false},
		{"chan receive (durable), locked to thread", 0, true},
		{"chan receive (durable), 5 minutes, locked to thread", 5 * time.Minute, true},
	} {
		for version, header := range map[string]string{
			"no-labels": "23 [" + state.header + ", synctest bubble 1]:",
			"go1.26":    "23 [" + state.header + `, synctest bubble 1 labels:{"tenant": "acme corp }: ], \"quoted\""}]:`,
			"go1.27":    "23 [" + state.header + `, synctest bubble 1] {tenant: "acme corp }: ], \"quoted\""}:`,
		} {
			t.Run(version+"/"+state.header, func(t *testing.T) {
				require.Equal(t, &Goroutine{
					ID:             23,
					State:          "chan receive (durable)",
					Wait:           state.wait,
					LockedToThread: state.locked,
				}, parseGoroutineHeader([]byte(header)), header)
			})
		}
	}
}

func TestParse_CgoFrames(t *testing.T) {
	const header = "goroutine 1 [syscall]:\n"
	const frame = "main.f()\n\t/main.go:1 +0x1\n"
	goFrame := &Frame{Func: "main.f", File: "/main.go", Line: 1}
	nonGo := &Frame{Func: "non-Go function"}
	for _, tt := range []struct {
		name   string
		input  string
		stack  []*Frame
		errs   []string
		wantID int
	}{
		{
			name:   "symbol and location",
			input:  header + "cLeaf\n\t/tmp/crash.c:3 pc=0x484c34\n" + frame,
			stack:  []*Frame{{Func: "cLeaf", File: "/tmp/crash.c", Line: 3}, goFrame},
			wantID: 1,
		},
		{
			name:   "no symbol and no location",
			input:  header + "non-Go function\n\tpc=0x1\n" + frame,
			stack:  []*Frame{nonGo, goFrame},
			wantID: 1,
		},
		{
			name:   "no symbolizer",
			input:  header + "non-Go function at pc=0x1111\nnon-Go function at pc=0x2222\n" + frame,
			stack:  []*Frame{nonGo, nonGo, goFrame},
			wantID: 1,
		},
		{
			// In a cgo callback stack, the runtime prints C frames between Go frames.
			name:   "C frame between Go frames",
			input:  header + frame + "cLeaf\n\t/tmp/crash.c:3 pc=0x484c34\n" + "main.g()\n\t/main.go:2 +0x1\n",
			stack:  []*Frame{goFrame, {Func: "cLeaf", File: "/tmp/crash.c", Line: 3}, {Func: "main.g", File: "/main.go", Line: 2}},
			wantID: 1,
		},
		{
			// A Go location line with fp/sp/pc registers after a line without
			// parentheses is not a C frame.
			name:  "Go location line with registers",
			input: header + "cLeaf\n\t/x.go:1 +0x1 fp=0x1 sp=0x1 pc=0x1\n" + frame,
			errs:  []string{`invalid function call on line 2: "cLeaf"`},
		},
		{
			name:  "symbol without a C location",
			input: header + "cLeaf\n\t/main.go:1 +0x1\n",
			errs:  []string{`invalid function call on line 2: "cLeaf"`},
		},
		{
			name:  "symbol at EOF",
			input: header + frame + "exit status 2",
			errs:  []string{`invalid function call on line 4: "exit status 2"`},
		},
		{
			name:   "demangled C++ with nested parens and pc only",
			input:  header + "demo::call(void (*)())\n\tpc=0x484c34\n" + frame,
			stack:  []*Frame{{Func: "demo::call(void (*)())"}, goFrame},
			wantID: 1,
		},
		{
			name:   "demangled C++ with nested parens and file location",
			input:  header + "demo::call(void (*)())\n\t/tmp/demo.cc:12 pc=0x484c34\n" + frame,
			stack:  []*Frame{{Func: "demo::call(void (*)())", File: "/tmp/demo.cc", Line: 12}, goFrame},
			wantID: 1,
		},
		{
			name:   "demangled C++ with args and pc only",
			input:  header + "ns::run(int)\n\tpc=0x484c34\n" + frame,
			stack:  []*Frame{{Func: "ns::run(int)"}, goFrame},
			wantID: 1,
		},
		{
			name:   "demangled C++ with args and file location",
			input:  header + "ns::run(int)\n\t/tmp/demo.cc:12 pc=0x484c34\n" + frame,
			stack:  []*Frame{{Func: "ns::run(int)", File: "/tmp/demo.cc", Line: 12}, goFrame},
			wantID: 1,
		},
		{
			name:   "demangled C++ with trailing const and pc only",
			input:  header + "ns::Foo::run(int) const\n\tpc=0x484c34\n" + frame,
			stack:  []*Frame{{Func: "ns::Foo::run(int) const"}, goFrame},
			wantID: 1,
		},
		{
			name:   "symbol before a goroutine header",
			input:  header + frame + "cLeaf\ngoroutine 2 [running]:\n" + frame,
			stack:  []*Frame{goFrame},
			errs:   []string{`invalid function call on line 4: "cLeaf"`},
			wantID: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gs, errs := Parse(strings.NewReader(tt.input))
			var errS []string
			for _, err := range errs {
				errS = append(errS, err.Error())
			}
			require.Equal(t, tt.errs, errS)
			if tt.stack == nil {
				require.Empty(t, gs)
				return
			}
			require.Len(t, gs, 1)
			require.Equal(t, tt.wantID, gs[0].ID)
			require.Equal(t, tt.stack, gs[0].Stack)
		})
	}
}

func TestParse_NestedParensFunc(t *testing.T) {
	const header = "goroutine 1 [running]:\n"
	const caller = "main.main()\n\t/path/file.go:20 +0x2\n"
	callerFrame := &Frame{Func: "main.main", File: "/path/file.go", Line: 20}

	for _, tt := range []struct {
		name    string
		input   string
		stack   []*Frame
		wantErr string
	}{
		{
			name:  "type eq struct with nested func pointer",
			input: header + "type:.eq.struct { a int; f *func(func()) }(0xc000010200, 0xc000010210)\n\t/path/file.go:10 +0x1\n" + caller,
			stack: []*Frame{
				{Func: "type:.eq.struct { a int; f *func(func()) }", File: "/path/file.go", Line: 10},
				callerFrame,
			},
		},
		{
			name:  "type eq struct with multi-level nested func signature",
			input: header + "type:.eq.struct { f func(func(int) (string, error)) }(0x1, 0x2)\n\t/path/file.go:10 +0x1\n" + caller,
			stack: []*Frame{
				{Func: "type:.eq.struct { f func(func(int) (string, error)) }", File: "/path/file.go", Line: 10},
				callerFrame,
			},
		},
		{
			name:    "unbalanced nested parens",
			input:   header + "type:.eq.struct { f *func(func() }(0x1, 0x2)\n\t/path/file.go:10 +0x1\n" + caller,
			wantErr: "invalid function call",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gs, errs := Parse(strings.NewReader(tt.input))
			if tt.wantErr != "" {
				require.Empty(t, gs)
				require.Len(t, errs, 1)
				require.ErrorContains(t, errs[0], tt.wantErr)
				return
			}
			require.Empty(t, errs)
			require.Len(t, gs, 1)
			require.Equal(t, tt.stack, gs[0].Stack)
		})
	}
}

type dump struct {
	header    headerLine
	stack     []frameLines
	createdBy frameLines
}

func (d *dump) String() string {
	s := d.header.String()
	for _, f := range d.stack {
		s += f.String()
	}
	s += d.createdBy.String()
	return s
}

type headerLine struct {
	Line    string
	WantG   *Goroutine
	WantErr string
}

func (h *headerLine) String() string {
	return h.Line + "\n"
}

type frameLines struct {
	fn   frameLine
	file frameLine
}

func (f *frameLines) String() string {
	return f.fn.Line + "\n" + f.file.Line + "\n"
}

type frameLine struct {
	Line      string
	WantFrame *Frame
	WantErr   string
}

// generator generates all possible goroutine stack trace permutations based on
// the given stack depths and line fragements.
type generator struct {
	minStack  int
	maxStack  int
	headers   []headerLine
	funcs     []frameLine
	files     []frameLine
	createdBy []frameLine
}

func (g *generator) Generate(n int) *dump {
	// keep going around in circles
	n = n % g.Permutations()

	header := n % len(g.headers)
	n = n / len(g.headers)

	cFn := n % len(g.createdBy)
	n = n / len(g.createdBy)
	cFile := n % len(g.files)
	n = n / len(g.files)

	var stack []frameLines
	for d := 0; d < g.maxStack && (n > 0 || d < g.minStack); d++ {
		fn := n % len(g.funcs)
		n = n / len(g.funcs)
		file := n % len(g.files)
		n = n / len(g.files)
		frame := frameLines{
			fn:   g.funcs[fn],
			file: g.files[file],
		}
		stack = append(stack, frame)
	}

	d := &dump{
		header: g.headers[header],
		stack:  stack,
		createdBy: frameLines{
			fn:   g.createdBy[cFn],
			file: g.files[cFile],
		},
	}
	return d
}

func (g *generator) Permutations() int {
	p := 0
	for d := g.minStack; d <= g.maxStack; d++ {
		pp := 1
		for frame := 0; frame < d; frame++ {
			pp = pp * len(g.files) * len(g.funcs)
		}
		p += len(g.headers) * pp * len(g.createdBy) * len(g.files)
	}
	return p
}

var fixtures = generator{
	// Testing larger stack depths greatly increases the number of permutations
	// but is unlikely to shake out more bugs, so a depth of 1 to 2 seems like
	// the sweet spot.
	minStack: 1,
	maxStack: 2,

	headers: []headerLine{
		{
			Line:  "goroutine 1 [chan receive]:",
			WantG: &Goroutine{ID: 1, State: "chan receive", Wait: 0},
		},
		{
			Line:  "goroutine 2 [IO Wait, locked to thread]:",
			WantG: &Goroutine{ID: 2, State: "IO Wait", Wait: 0, LockedToThread: true},
		},
		{
			Line:  "goroutine 23 [select, 5 minutes]:",
			WantG: &Goroutine{ID: 23, State: "select", Wait: 5 * time.Minute},
		},
		{
			Line:  "goroutine 42 [select, 5 minutes, locked to thread]:",
			WantG: &Goroutine{ID: 42, State: "select", Wait: 5 * time.Minute, LockedToThread: true},
		},
		{
			Line:    "goroutine 23 []:",
			WantErr: "invalid goroutine header",
		},
		{
			Line:    "goroutine ",
			WantErr: "invalid goroutine header",
		},
		{
			Line:    "goroutine 1 [chan receive]:\n",
			WantErr: "invalid function call",
		},
	},

	funcs: []frameLine{
		{
			Line:      "main.main()",
			WantFrame: &Frame{Func: "main.main"},
		},
		{
			Line:      "runtime.goparkunlock(...)",
			WantFrame: &Frame{Func: "runtime.goparkunlock"},
		},
		{
			Line:      "net/http.(*persistConn).writeLoop(0xc0001a5c20)",
			WantFrame: &Frame{Func: "net/http.(*persistConn).writeLoop"},
		},
		{
			Line:    "foo.bar",
			WantErr: "invalid function call",
		},
		{
			Line:    "foo.bar(",
			WantErr: "invalid function call",
		},
		{
			Line:    "net/http.(*persistConn).writeLoop(0xc0",
			WantErr: "invalid function call",
		},
		{
			Line:    "net/http.(*persist",
			WantErr: "invalid function call",
		},
		{
			Line:    "net/http.*persist)(",
			WantErr: "invalid function call",
		},
		{
			Line:    "net/http.(*persist))",
			WantErr: "invalid function call",
		},
		{
			Line:    "net/http.((*persist)",
			WantErr: "invalid function call",
		},
		{
			Line:    "()",
			WantErr: "invalid function call",
		},
	},

	files: []frameLine{
		{
			Line:      "\t/go/src/example.org/example/main.go:231 +0x1187",
			WantFrame: &Frame{File: "/go/src/example.org/example/main.go", Line: 231},
		},
		{
			Line:      "\t/root/go1.15.6.linux.amd64/src/runtime/proc.go:312",
			WantFrame: &Frame{File: "/root/go1.15.6.linux.amd64/src/runtime/proc.go", Line: 312},
		},
		{
			Line:    "/root/go1.15.6.linux.amd64/src/runtime/proc.go:312",
			WantErr: "invalid file:line ref",
		},
		{
			Line:    "",
			WantErr: "invalid file:line ref",
		},
	},

	createdBy: []frameLine{
		{
			Line:      "created by net/http.(*Server).Serve",
			WantFrame: &Frame{Func: "net/http.(*Server).Serve"},
		},
		{
			Line:      "created by github.com/example.org/example/k8s.io/klog.init.0",
			WantFrame: &Frame{Func: "github.com/example.org/example/k8s.io/klog.init.0"},
		},
	},
}

func BenchmarkGostackparse(b *testing.B) {
	data, err := ioutil.ReadFile(filepath.Join("test-fixtures", "waitsince.txt"))
	require.NoError(b, err)

	b.ResetTimer()
	b.ReportAllocs()

	start := time.Now()
	parsedBytes := 0
	for i := 0; i < b.N; i++ {
		parsedBytes += len(data)
		gs, err := Parse(bytes.NewReader(data))
		if err != nil {
			b.Fatal(err)
		} else if l := len(gs); l != 9 {
			b.Fatal(l)
		}
	}

	mbPerSec := float64(parsedBytes) / time.Since(start).Seconds() / 1024 / 1024
	b.ReportMetric(mbPerSec, "MiB/s")
}

func BenchmarkParse_Small(b *testing.B) {
	data, err := ioutil.ReadFile(filepath.Join("test-fixtures", "lockedm.txt"))
	require.NoError(b, err)

	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gs, errs := Parse(bytes.NewReader(data))
		if len(errs) != 0 {
			b.Fatal(errs)
		}
		if len(gs) != 1 {
			b.Fatalf("got %d goroutines, want 1", len(gs))
		}
	}
}

func BenchmarkParse_Large(b *testing.B) {
	base, err := ioutil.ReadFile(filepath.Join("test-fixtures", "waitsince.txt"))
	require.NoError(b, err)

	const repeats = 55
	var buf bytes.Buffer
	buf.Grow((len(base) + 1) * repeats)
	for i := 0; i < repeats; i++ {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.Write(base)
	}
	data := buf.Bytes()

	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gs, errs := Parse(bytes.NewReader(data))
		if len(errs) != 0 {
			b.Fatal(errs)
		}
		if len(gs) != 9*repeats {
			b.Fatalf("got %d goroutines, want %d", len(gs), 9*repeats)
		}
	}
}

func BenchmarkParse_DeepRecursive(b *testing.B) {
	const depth = 100
	var buf bytes.Buffer
	buf.WriteString("goroutine 1 [running]:\n")
	for i := 0; i < depth; i++ {
		fmt.Fprintf(&buf, "github.com/example/app/internal/worker.recurse(0x%x)\n\t/src/github.com/example/app/internal/worker/recurse.go:42 +0x2a\n", i)
	}
	buf.WriteString("main.main()\n\t/src/github.com/example/app/cmd/server/main.go:18 +0x15\n")
	data := buf.Bytes()

	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gs, errs := Parse(bytes.NewReader(data))
		if len(errs) != 0 {
			b.Fatal(errs)
		}
		if len(gs) != 1 || len(gs[0].Stack) != depth+1 {
			b.Fatalf("unexpected parse result: goroutines=%d", len(gs))
		}
	}
}

// Using go:embed to load test fixtures into memory, so the internal fuzzing infra doesn't need to handle individual files
// along with the fuzzer binary.
//
//go:embed test-fixtures/*.txt
var testFixtures embed.FS

func FuzzParse(f *testing.F) {
	files, err := testFixtures.ReadDir("test-fixtures")
	require.NoError(f, err)

	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".txt") {
			body, err := testFixtures.ReadFile(filepath.Join("test-fixtures", file.Name()))
			require.NoError(f, err)
			f.Add(body)
		}
	}
	// Regression tests
	// panic: runtime error: slice bounds out of range [28:26]
	f.Add([]byte("goroutine 0 [0]:\n0()\n\t:0\n[originating from goroutine "))
	f.Add([]byte("goroutine 1 gp=0xc000002380 m=0 mp=0x1029c0 [running]:\nmain.main()\n\t/main.go:1\n"))
	f.Add([]byte("goroutine 7 [sleep] {handler: checkout, tenant: \"acme corp }: ], \\\"quoted\\\"\"}:\nmain.main()\n\t/main.go:1\n"))
	f.Add([]byte("goroutine 7 [sleep labels:{\"handler\": \"checkout\", \"tenant\": \"acme corp }: ], \\\"quoted\\\"\"}]:\nmain.main()\n\t/main.go:1\n"))
	f.Add([]byte("goroutine 7 [chan receive (durable), synctest bubble 1]:\nmain.main()\n\t/main.go:1\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		gs, errs := Parse(bytes.NewReader(data))
		kept, keptErrs := ParseWithOptions(bytes.NewReader(data), ParseOptions{KeepIncomplete: true})
		require.Equal(t, errs, keptErrs)
		checkParseSuperset(t, gs, kept, errs)
		if len(errs) != 0 {
			t.Skip()
		}
		// Invariant checks
		for _, g := range gs {
			for _, f := range g.Stack {
				if f.Func == "" {
					t.Errorf("func is empty: %+v", f)
				}
			}
		}
	})
}

// This is a regression test for a panic on a truncated line with an [originating from goroutine prefix.
func TestCrashRegression(t *testing.T) {
	crashPayload := []byte("goroutine 0 [0]:\n0()\n\t:0\n[originating from goroutine ")
	_, _ = Parse(bytes.NewReader(crashPayload))
}

func TestFuzzCorupus(t *testing.T) {
	if os.Getenv("FUZZ_CORPUS") == "" {
		t.Skip("set FUZZ_CORPUS=true to generate fuzz corpus")
	}
	dir := "corpus"
	tests := fixtures.Permutations()
	require.NoError(t, os.MkdirAll(dir, 0755))
	for i := 0; i < tests; i++ {
		dump := fixtures.Generate(i)
		name := filepath.Join(dir, fmt.Sprintf("%d.txt", i))
		require.NoError(t, ioutil.WriteFile(name, []byte(dump.String()), 0666))
	}
}

func Test_parseFileAllocs(t *testing.T) {
	// Many ":digit" pairs in a file name must still copy the name only once.
	line := []byte("\t/" + strings.Repeat(":1", 1<<10))
	var f Frame
	require.Equal(t, 1.0, testing.AllocsPerRun(10, func() { parseFile(line, &f) }))
}

func Test_parseFile(t *testing.T) {
	tests := []struct {
		name       string
		line       string
		wantFrame  Frame
		wantReturn bool
	}{
		{
			name:       "empty",
			line:       "",
			wantFrame:  Frame{},
			wantReturn: false,
		},
		{
			name: "simple",
			line: "\t/root/go1.15.6.linux.amd64/src/net/http/server.go:2969 +0x36c",
			wantFrame: Frame{
				File: "/root/go1.15.6.linux.amd64/src/net/http/server.go",
				Line: 2969,
			},
			wantReturn: true,
		},
		{
			name: "simple+space",
			line: "\t/root/go1.15.6.linux.amd64/src/net/http/cool server.go:2969 +0x36c",
			wantFrame: Frame{
				File: "/root/go1.15.6.linux.amd64/src/net/http/cool server.go",
				Line: 2969,
			},
			wantReturn: true,
		},
		{
			name: "no-relative-pc",
			line: "\t/root/go1.15.6.linux.amd64/src/net/http/server.go:2969",
			wantFrame: Frame{
				File: "/root/go1.15.6.linux.amd64/src/net/http/server.go",
				Line: 2969,
			},
			wantReturn: true,
		},
		{
			name: "no-relative-pc+space",
			line: "\t/root/go1.15.6.linux.amd64/src/net/http/cool server.go:2969",
			wantFrame: Frame{
				File: "/root/go1.15.6.linux.amd64/src/net/http/cool server.go",
				Line: 2969,
			},
			wantReturn: true,
		},
		{
			name:       "colon and digits in a directory",
			line:       "\t/tmp/dir:123/main.go:2 +0x2c",
			wantFrame:  Frame{File: "/tmp/dir:123/main.go", Line: 2},
			wantReturn: true,
		},
		{
			name:       "colon and digits twice",
			line:       "\t/a:1:2",
			wantFrame:  Frame{File: "/a:1", Line: 2},
			wantReturn: true,
		},
		{
			name:       "colon and digits without line",
			line:       "\t/tmp/dir:123/main.go",
			wantFrame:  Frame{},
			wantReturn: false,
		},
		{
			name:       "colon, digits, and space in path",
			line:       "\t/tmp/release:12 branch/main.go:34 +0x1",
			wantFrame:  Frame{File: "/tmp/release:12 branch/main.go", Line: 34},
			wantReturn: true,
		},
		{
			name:       "colon, digits, and space in path without offset",
			line:       "\t/tmp/release:12 branch/main.go:34",
			wantFrame:  Frame{File: "/tmp/release:12 branch/main.go", Line: 34},
			wantReturn: true,
		},
		{
			name:       "colon, digits, and space in path with registers",
			line:       "\t/tmp/release:12 branch/main.go:34 +0x1 fp=0x1 sp=0x2 pc=0x3",
			wantFrame:  Frame{File: "/tmp/release:12 branch/main.go", Line: 34},
			wantReturn: true,
		},
		{
			name:       "colon, digits, and space without line",
			line:       "\t/tmp/release:12 branch/main.go",
			wantFrame:  Frame{},
			wantReturn: false,
		},
		{
			name:       "colon and overflowing digits in path",
			line:       "\t/tmp/build:20261216123345123456/main.go:34 +0x1",
			wantFrame:  Frame{File: "/tmp/build:20261216123345123456/main.go", Line: 34},
			wantReturn: true,
		},
	}
	for _, tt := range tests {
		if len(tt.line) > 1 {
			tt.name = "windows+" + tt.name
			tt.line = "\tC:" + tt.line[1:]
			if tt.wantFrame.File != "" {
				tt.wantFrame.File = "C:" + tt.wantFrame.File
			}
			tests = append(tests, tt)
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var f Frame
			got := parseFile([]byte(tt.line), &f)
			if got != tt.wantReturn {
				t.Fatalf("got=%v want=%v", got, tt.wantReturn)
			} else if f != tt.wantFrame {
				t.Fatalf("got=%+v want=%+v", f, tt.wantFrame)
			}
		})
	}
}

func Test_parseFile_LineOverflow(t *testing.T) {
	var f Frame
	require.False(t, parseFile([]byte("\t/tmp/main.go:99999999999999999999 +0x1"), &f))
	require.Equal(t, Frame{}, f)
	require.False(t, parseFile([]byte("\t/tmp/main.go:99999999999999999999"), &f))
	require.Equal(t, Frame{}, f)
}

func TestParse_OverflowingDigitsInPath(t *testing.T) {
	dump := "goroutine 1 [running]:\nmain.main()\n\t/tmp/build:20261216123345123456/main.go:34 +0x1\n"
	gs, errs := Parse(strings.NewReader(dump))
	require.Empty(t, errs)
	require.Equal(t, []*Goroutine{
		{
			ID:    1,
			State: "running",
			Stack: []*Frame{
				{
					Func: "main.main",
					File: "/tmp/build:20261216123345123456/main.go",
					Line: 34,
				},
			},
		},
	}, gs)
}

func TestParse_UnbalancedParenBeforePCAborts(t *testing.T) {
	dump := "goroutine 1 [running]:\ngarbage(\n\tpc=0x1234\n"
	gs, errs := Parse(strings.NewReader(dump))
	require.Len(t, errs, 1)
	require.Empty(t, gs)
}
