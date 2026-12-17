// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package gostackparse

import (
	"bytes"
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/stretchr/testify/require"
)

var referenceGoroutineHeaderRegexp = regexp.MustCompile(
	`^(\d+) [^[]*\[([^,\]{]+)(?:, (\d+) minutes)?(, locked to thread)?(?:, synctest bubble \d+)?(?: labels:\{.*\})?\](?: \{.*\})?:$`,
)

func parseGoroutineHeaderReference(line []byte) *Goroutine {
	m := referenceGoroutineHeaderRegexp.FindSubmatch(line)
	if len(m) != 5 {
		return nil
	}
	g := &Goroutine{
		State:          string(m[2]),
		LockedToThread: len(m[4]) > 0,
	}
	if strings.HasSuffix(g.State, " minutes") {
		return nil
	}
	id, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return nil
	}
	g.ID = id
	if len(m[3]) > 0 {
		min, err := strconv.Atoi(string(m[3]))
		if err != nil {
			return nil
		}
		g.Wait = time.Duration(min) * time.Minute
	}
	return g
}

func TestParseGoroutineHeader_PropertyEquivalenceWithRegexp(t *testing.T) {
	rng := rand.New(rand.NewSource(101))

	states := []string{
		"running",
		"chan receive",
		"IO wait",
		"sleep",
		"select",
		"chan receive (durable)",
		"custom state",
		"abc minutes",
		"sleep labels:",
		" labels:",
		"a",
	}
	tokens := []string{
		"", " ", "0", "1", "42", "99999999999999999999",
		"[", "]", "{", "}", ",", ":", "\n",
		"gp=0xc0001 m=0 ", "sleep", " minutes",
		", 5 minutes", ", abc minutes", ", 99999999999999999999 minutes",
		", locked to thread", ", synctest bubble 1", ", synctest bubble ",
		" labels:{", " labels:{}", " labels:{\"k\": \"] {\"}",
		" {k: v}", " {}", " {", "}] {", "}]", "foo",
	}

	edgeCases := []string{
		"1 [a]:",
		"1 [a] {}:",
		"1 [a] {:",
		"1 [a labels:{}]:",
		"1 [a labels:{]:",
		"1 [a labels:{}] {}:",
		"1 [a labels:{}] {:",
		"1 [ labels:{a}]:",
		"1 [sleep labels:]:",
		"1 [sleep labels:{a} labels:{b}]:",
		"1 [sleep labels:{a}] {b}]:",
		"1 [sleep labels:{a}] {b}}:",
		"1 [sleep labels:{a\nb}]:",
		"1 [sleep] {a\nb}:",
		"1 foo\nbar [sleep]:",
		"1 [sleep, 5 minutesfoo]:",
		"1 [sleep, locked to threadfoo]:",
		"1 [sleep, synctest bubble 1foo]:",
		"1 [sleep, 5 minutes, 6 minutes]:",
		"1 [sleep, locked to thread, 5 minutes]:",
		"1 [sleep, 5 minutes, locked to thread, synctest bubble 3 labels:{\"a\": \"}] {\"}] {b: \"c\"}:",
		"99999999999999999999 [running]:",
		"1 [running, 99999999999999999999 minutes]:",
		"1[running]:",
		"1 [running]",
		"",
		"1 []:",
	}
	for _, tc := range edgeCases {
		b := []byte(tc)
		require.Equal(t, parseGoroutineHeaderReference(b), parseGoroutineHeader(b), "input=%q", tc)
	}

	for i := 0; i < 2000; i++ {
		var sb strings.Builder
		if rng.Intn(3) == 0 {
			n := rng.Intn(8) + 1
			for j := 0; j < n; j++ {
				sb.WriteString(tokens[rng.Intn(len(tokens))])
			}
		} else {
			fmt.Fprintf(&sb, "%d ", rng.Intn(10000))
			if rng.Intn(2) == 0 {
				sb.WriteString("gp=0xc000002380 m=0 mp=0x1029c0 ")
			}
			sb.WriteByte('[')
			sb.WriteString(states[rng.Intn(len(states))])
			if rng.Intn(2) == 0 {
				fmt.Fprintf(&sb, ", %d minutes", rng.Intn(1000))
			}
			if rng.Intn(2) == 0 {
				sb.WriteString(", locked to thread")
			}
			if rng.Intn(2) == 0 {
				fmt.Fprintf(&sb, ", synctest bubble %d", rng.Intn(10))
			}
			if rng.Intn(2) == 0 {
				sb.WriteString(` labels:{"k": "v ] {"}`)
			}
			sb.WriteByte(']')
			if rng.Intn(2) == 0 {
				sb.WriteString(` {k: "v }:"}`)
			}
			if rng.Intn(10) != 0 {
				sb.WriteByte(':')
			}
		}
		b := []byte(sb.String())
		require.Equal(t, parseGoroutineHeaderReference(b), parseGoroutineHeader(b), "iter=%d input=%q", i, sb.String())
	}

	cfg := &quick.Config{MaxCount: 500, Rand: rng}
	err := quick.Check(func(raw []byte) bool {
		return reflect.DeepEqual(parseGoroutineHeaderReference(raw), parseGoroutineHeader(raw))
	}, cfg)
	require.NoError(t, err)
}

type generatedDump struct {
	text       []byte
	goroutines []*Goroutine
}

func generateValidDump(rng *rand.Rand, numGoroutines int) generatedDump {
	knownStates := []string{
		"running",
		"runnable",
		"chan receive",
		"chan send",
		"select",
		"sleep",
		"IO wait",
		"syscall",
		"semacquire",
		"sync.Mutex.Lock",
		"chan receive (durable)",
	}
	customStates := []string{
		"custom wait alpha",
		"custom wait beta",
		"trace reader (blocked)",
	}
	commonFuncs := []string{
		"main.main",
		"runtime.gopark",
		"internal/poll.runtime_pollWait",
		"internal/poll.(*pollDesc).wait",
		"net/http.(*Server).Serve",
		"net/http.(*persistConn).readLoop",
		"type:.eq.struct { a int; f *func(func()) }",
		"type:.eq.struct { f func(func(int) (string, error)) }",
		"github.com/DataDog/gostackparse.workerLoop",
	}
	commonFiles := []string{
		"/usr/local/go/src/runtime/proc.go",
		"/usr/local/go/src/internal/poll/fd_poll_runtime.go",
		"/usr/local/go/src/net/http/server.go",
		"/src/app/main.go",
		"/tmp/release:12 branch/worker.go",
		"/tmp/dir:123/handler.go",
		`C:\src\app\cool server.go`,
	}
	cgoPairs := []struct {
		funcLine string
		fileLine string
		want     Frame
	}{
		{
			funcLine: "non-Go function at pc=0x484c34",
			want:     Frame{Func: "non-Go function"},
		},
		{
			funcLine: "non-Go function",
			fileLine: "\tpc=0x484c34",
			want:     Frame{Func: "non-Go function"},
		},
		{
			funcLine: "cLeaf",
			fileLine: "\t/tmp/crash.c:3 pc=0x484c34",
			want:     Frame{Func: "cLeaf", File: "/tmp/crash.c", Line: 3},
		},
		{
			funcLine: "demo::call(void (*)())",
			fileLine: "\tpc=0x484c34",
			want:     Frame{Func: "demo::call(void (*)())"},
		},
		{
			funcLine: "demo::call(void (*)())",
			fileLine: "\t/tmp/demo.cc:12 pc=0x484c34",
			want:     Frame{Func: "demo::call(void (*)())", File: "/tmp/demo.cc", Line: 12},
		},
		{
			funcLine: "ns::Foo::run(int) const",
			fileLine: "\tpc=0xdeadbeef",
			want:     Frame{Func: "ns::Foo::run(int) const"},
		},
	}

	var buf bytes.Buffer
	eol := "\n"
	if rng.Intn(3) == 0 {
		eol = "\r\n"
	}

	if rng.Intn(3) == 0 {
		buf.WriteString("runtime stack:" + eol + "runtime.throw(0x1)" + eol + "\truntime/panic.go:1" + eol + eol)
	}

	writeFrame := func(g *Goroutine, uniqueSuffix int) {
		if rng.Intn(10) == 0 {
			cp := cgoPairs[rng.Intn(len(cgoPairs))]
			buf.WriteString(cp.funcLine + eol)
			if cp.fileLine != "" {
				buf.WriteString(cp.fileLine + eol)
			}
			f := cp.want
			g.Stack = append(g.Stack, &f)
			return
		}

		var fn string
		if rng.Intn(4) == 0 {
			fn = fmt.Sprintf("pkg/unique%d.(*Worker).Run", uniqueSuffix)
		} else {
			fn = commonFuncs[rng.Intn(len(commonFuncs))]
		}
		var file string
		if rng.Intn(4) == 0 {
			file = fmt.Sprintf("/src/unique/file_%d.go", uniqueSuffix)
		} else {
			file = commonFiles[rng.Intn(len(commonFiles))]
		}
		lineNo := rng.Intn(5000) + 1

		switch rng.Intn(4) {
		case 0:
			buf.WriteString(fn + "()" + eol)
		case 1:
			buf.WriteString(fn + "(...)" + eol)
		case 2:
			fmt.Fprintf(&buf, "%s(0x%x, 0x%x)%s", fn, rng.Intn(0xffff), rng.Intn(0xffff), eol)
		case 3:
			fmt.Fprintf(&buf, "%s({0x%x?, 0x%x?})%s", fn, rng.Intn(0xffff), rng.Intn(0xffff), eol)
		}

		switch rng.Intn(4) {
		case 0:
			fmt.Fprintf(&buf, "\t%s:%d%s", file, lineNo, eol)
		case 1:
			fmt.Fprintf(&buf, "\t%s:%d +0x%x%s", file, lineNo, rng.Intn(0xfff)+1, eol)
		case 2:
			fmt.Fprintf(&buf, "\t%s:%d +0x%x fp=0x%x sp=0x%x pc=0x%x%s", file, lineNo, rng.Intn(0xff)+1, rng.Intn(0xffff), rng.Intn(0xffff), rng.Intn(0xffff), eol)
		case 3:
			fmt.Fprintf(&buf, "\t%s:%d fp=0x%x sp=0x%x%s", file, lineNo, rng.Intn(0xffff), rng.Intn(0xffff), eol)
		}

		g.Stack = append(g.Stack, &Frame{Func: fn, File: file, Line: lineNo})
	}

	writeCreatedBy := func(g *Goroutine, uniqueSuffix int) {
		fn := commonFuncs[rng.Intn(len(commonFuncs))]
		if strings.Contains(fn, " ") {
			fn = "main.spawnWorker"
		}
		file := commonFiles[rng.Intn(len(commonFiles))]
		lineNo := rng.Intn(2000) + 1
		if rng.Intn(2) == 0 {
			fmt.Fprintf(&buf, "created by %s in goroutine %d%s", fn, rng.Intn(100)+1, eol)
		} else {
			fmt.Fprintf(&buf, "created by %s%s", fn, eol)
		}
		fmt.Fprintf(&buf, "\t%s:%d +0x%x%s", file, lineNo, rng.Intn(0xff)+1, eol)
		g.CreatedBy = &Frame{Func: fn, File: file, Line: lineNo}
	}

	goroutines := make([]*Goroutine, 0, numGoroutines)
	for gi := 0; gi < numGoroutines; gi++ {
		if gi > 0 {
			buf.WriteString(eol)
		}
		id := gi*3 + 1 + rng.Intn(3)
		var state string
		switch rng.Intn(5) {
		case 0:
			state = customStates[rng.Intn(len(customStates))]
		case 1:
			state = fmt.Sprintf("unique-state-%d", gi)
		default:
			state = knownStates[rng.Intn(len(knownStates))]
		}
		var wait time.Duration
		waitStr := ""
		if rng.Intn(3) == 0 {
			mins := rng.Intn(500) + 1
			wait = time.Duration(mins) * time.Minute
			waitStr = fmt.Sprintf(", %d minutes", mins)
		}
		locked := rng.Intn(4) == 0
		lockedStr := ""
		if locked {
			lockedStr = ", locked to thread"
		}
		gpStr := ""
		if rng.Intn(2) == 0 {
			gpStr = fmt.Sprintf("gp=0x%x m=0 mp=0x%x ", 0xc000000000+gi*0x100, 0x579480)
		}
		synctestStr := ""
		if rng.Intn(5) == 0 {
			synctestStr = fmt.Sprintf(", synctest bubble %d", rng.Intn(4)+1)
		}
		labelInside := ""
		labelOutside := ""
		switch rng.Intn(4) {
		case 0:
			labelInside = ` labels:{"handler": "checkout", "k": "] {"}`
		case 1:
			labelOutside = ` {handler: checkout, k: "}: ]"}`
		}

		fmt.Fprintf(&buf, "goroutine %d %s[%s%s%s%s%s]%s:%s", id, gpStr, state, waitStr, lockedStr, synctestStr, labelInside, labelOutside, eol)

		g := &Goroutine{
			ID:             id,
			State:          state,
			Wait:           wait,
			LockedToThread: locked,
		}

		depth := rng.Intn(10) + 1
		if rng.Intn(15) == 0 {
			depth = rng.Intn(40) + 20
		}
		for fi := 0; fi < depth; fi++ {
			writeFrame(g, gi*100+fi)
		}
		if rng.Intn(6) == 0 {
			if rng.Intn(2) == 0 {
				buf.WriteString("...additional frames elided..." + eol)
			} else {
				fmt.Fprintf(&buf, "...%d frames elided...%s", rng.Intn(100)+1, eol)
			}
			g.FramesElided = true
		}
		if rng.Intn(2) == 0 {
			writeCreatedBy(g, gi)
		}

		cur := g
		ancestors := 0
		if rng.Intn(4) == 0 {
			ancestors = rng.Intn(3) + 1
		}
		for ai := 0; ai < ancestors; ai++ {
			ancID := 10000 + gi*10 + ai
			fmt.Fprintf(&buf, "[originating from goroutine %d]:%s", ancID, eol)
			anc := &Goroutine{ID: ancID}
			ancDepth := rng.Intn(4) + 1
			for fi := 0; fi < ancDepth; fi++ {
				writeFrame(anc, gi*1000+ai*10+fi)
			}
			if rng.Intn(2) == 0 {
				writeCreatedBy(anc, gi*1000+ai)
			}
			cur.Ancestor = anc
			cur = anc
		}

		goroutines = append(goroutines, g)
	}

	return generatedDump{
		text:       buf.Bytes(),
		goroutines: goroutines,
	}
}

func cloneGoroutines(gs []*Goroutine) []*Goroutine {
	if gs == nil {
		return nil
	}
	out := make([]*Goroutine, len(gs))
	for i, g := range gs {
		out[i] = cloneGoroutine(g)
	}
	return out
}

func cloneGoroutine(g *Goroutine) *Goroutine {
	if g == nil {
		return nil
	}
	cp := *g
	if g.Stack != nil {
		cp.Stack = make([]*Frame, len(g.Stack))
		for i, f := range g.Stack {
			fc := *f
			cp.Stack[i] = &fc
		}
	}
	if g.CreatedBy != nil {
		fc := *g.CreatedBy
		cp.CreatedBy = &fc
	}
	cp.Ancestor = cloneGoroutine(g.Ancestor)
	return &cp
}

func TestParse_PropertyRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	counts := []int{1, 1, 2, 3, 7, 8, 9, 15, 16, 17, 32, 65, 130}
	for _, n := range counts {
		for trial := 0; trial < 5; trial++ {
			d := generateValidDump(rng, n)
			got, errs := Parse(bytes.NewReader(d.text))
			require.Empty(t, errs, "n=%d trial=%d", n, trial)
			require.Equal(t, d.goroutines, got, "n=%d trial=%d", n, trial)
		}
	}
}

func TestParse_PropertyIsolation(t *testing.T) {
	rng := rand.New(rand.NewSource(77))
	for _, n := range []int{1, 3, 12, 40} {
		d := generateValidDump(rng, n)
		input := append([]byte(nil), d.text...)

		got, errs := Parse(bytes.NewReader(input))
		require.Empty(t, errs)
		require.Equal(t, d.goroutines, got)

		for i := range input {
			input[i] = 'X'
		}
		_, _ = Parse(strings.NewReader("goroutine 999 [syscall]:\nother.fn()\n\t/other/path.go:99 +0x1\n"))
		require.Equal(t, d.goroutines, got, "mutating input or reusing scanner pool corrupted result for n=%d", n)

		snap := cloneGoroutines(got)
		for i := range got {
			g := got[i]
			g.ID += 99999
			g.State = "MUTATED_STATE"
			g.Wait = 999 * time.Hour
			g.LockedToThread = !g.LockedToThread
			g.FramesElided = !g.FramesElided
			g.Incomplete = !g.Incomplete

			for j, f := range g.Stack {
				f.Func = fmt.Sprintf("MUTATED_FUNC_%d_%d", i, j)
				f.File = fmt.Sprintf("MUTATED_FILE_%d_%d", i, j)
				f.Line = -1
			}
			g.Stack = append(g.Stack, &Frame{Func: "APPENDED", File: "/appended.go", Line: 777})
			if g.CreatedBy != nil {
				g.CreatedBy.Func = "MUTATED_CREATED_BY"
				g.CreatedBy.File = "/mutated_cb.go"
				g.CreatedBy.Line = -2
			}
			for anc := g.Ancestor; anc != nil; anc = anc.Ancestor {
				anc.ID = -3
				for _, af := range anc.Stack {
					af.Func = "MUTATED_ANC"
					af.File = "/mutated_anc.go"
					af.Line = -4
				}
				anc.Stack = append(anc.Stack, &Frame{Func: "ANC_APPENDED"})
			}

			for k := i + 1; k < len(got); k++ {
				require.Equal(t, snap[k], got[k], "mutating goroutine %d affected goroutine %d (n=%d)", i, k, n)
			}
		}
	}
}

func TestParse_PropertyMalformedAndKeepIncomplete(t *testing.T) {
	rng := rand.New(rand.NewSource(99))

	malformedBlocks := []string{
		"goroutine \n",
		"goroutine abc [running]:\nmain.f()\n\t/main.go:1\n",
		"goroutine 1 []:\nmain.f()\n\t/main.go:1\n",
		"goroutine 1 [bad minutes]:\nmain.f()\n\t/main.go:1\n",
		"goroutine 10 [running]:\nbadFunc(\n\t/main.go:1\n",
		"goroutine 11 [running]:\nmain.ok()\n\t/main.go:1\nbad)(func\n\t/main.go:2\n",
		"goroutine 12 [running]:\nmain.ok()\n\t/main.go:1\nmain.badfile()\n/no/leading/tab.go:2\n",
		"goroutine 13 [running]:\nmain.ok()\n\t/main.go:1\nmain.overflow()\n\t/main.go:99999999999999999999 +0x1\n",
		"goroutine 14 [running]:\nmain.ok()\n\t/main.go:1\n[originating from goroutine abc]:\nmain.anc()\n\t/main.go:2\n",
		"goroutine 15 [running]:\nmain.ok()\n\t/main.go:1\ncreated by main.spawn\n\t/main.go:bad\n",
	}

	for trial := 0; trial < 100; trial++ {
		var buf bytes.Buffer
		wantValidCount := 0
		wantErrCount := 0
		wantKeptCount := 0

		blocks := rng.Intn(12) + 2
		for b := 0; b < blocks; b++ {
			if b > 0 {
				buf.WriteByte('\n')
			}
			if rng.Intn(2) == 0 {
				d := generateValidDump(rng, 1)
				buf.Write(d.text)
				wantValidCount++
				wantKeptCount++
			} else {
				idx := rng.Intn(len(malformedBlocks))
				buf.WriteString(malformedBlocks[idx])
				wantErrCount++
				if idx >= 4 {
					wantKeptCount++
				}
			}
		}

		data := buf.Bytes()
		defaults, errs := Parse(bytes.NewReader(data))
		kept, keptErrs := ParseWithOptions(bytes.NewReader(data), ParseOptions{KeepIncomplete: true})

		require.Equal(t, errs, keptErrs, "trial=%d", trial)
		require.Len(t, errs, wantErrCount, "trial=%d\n%s", trial, data)
		require.Len(t, defaults, wantValidCount, "trial=%d\n%s", trial, data)
		require.Len(t, kept, wantKeptCount, "trial=%d\n%s", trial, data)
		checkParseSuperset(t, defaults, kept, errs)

		for _, g := range defaults {
			require.False(t, g.Incomplete)
			for _, f := range g.Stack {
				require.NotEmpty(t, f.Func)
			}
		}
		incompleteCount := 0
		for _, g := range kept {
			if g.Incomplete {
				incompleteCount++
			}
			for _, f := range g.Stack {
				require.NotEmpty(t, f.Func)
			}
		}
		require.Equal(t, wantKeptCount-wantValidCount, incompleteCount, "trial=%d", trial)
	}

	for trial := 0; trial < 50; trial++ {
		d := generateValidDump(rng, rng.Intn(5)+1)
		for cut := 0; cut < 15; cut++ {
			pos := rng.Intn(len(d.text) + 1)
			truncated := d.text[:pos]
			defaults, errs := Parse(bytes.NewReader(truncated))
			kept, keptErrs := ParseWithOptions(bytes.NewReader(truncated), ParseOptions{KeepIncomplete: true})
			require.Equal(t, errs, keptErrs, "trial=%d pos=%d", trial, pos)
			checkParseSuperset(t, defaults, kept, errs)
		}
	}

	cfg := &quick.Config{MaxCount: 300, Rand: rng}
	err := quick.Check(func(raw []byte) bool {
		defaults, errs := Parse(bytes.NewReader(raw))
		kept, keptErrs := ParseWithOptions(bytes.NewReader(raw), ParseOptions{KeepIncomplete: true})
		if !reflect.DeepEqual(errs, keptErrs) {
			return false
		}
		if len(kept) < len(defaults) {
			return false
		}
		for _, g := range defaults {
			if g.Incomplete {
				return false
			}
		}
		return true
	}, cfg)
	require.NoError(t, err)
}
