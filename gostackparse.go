// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2021 Datadog, Inc.

// Package gostackparse parses goroutines stack traces as produced by panic()
// or debug.Stack() at ~300 MiB/s.
package gostackparse

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type parserState int

const (
	stateHeader = iota
	stateStackFunc
	stateStackFile
	stateCreatedBy
	stateCreatedByFunc
	stateCreatedByFile
	stateOriginatingFrom
	stateCgoFile
)

// Parse parses a goroutines stack trace dump as produced by runtime.Stack().
// The parser is forgiving and will continue parsing even when encountering
// unexpected data. When this happens it will try to discard the entire
// goroutine that encountered the problem and continue with the next one. It
// will also return an error for every goroutine that couldn't be parsed. If
// all goroutines were parsed successfully, the []error slice is empty.
func Parse(r io.Reader) ([]*Goroutine, []error) {
	return ParseWithOptions(r, ParseOptions{})
}

// ParseOptions configures ParseWithOptions. The zero value gives the same result as Parse.
type ParseOptions struct {
	// KeepIncomplete keeps a goroutine whose stack could not be fully parsed,
	// with the frames parsed before the error, instead of discarding it.
	// Kept goroutines have Incomplete set. An error is still returned for each one.
	KeepIncomplete bool

	// MaxLineSize is the largest number of bytes a line, including its line
	// ending, can have. A last line without a line ending is guaranteed to
	// fit only at one byte less. Zero or less uses bufio.MaxScanTokenSize (64 KiB).
	MaxLineSize int
}

// ParseWithOptions parses a goroutine stack trace dump with the given options.
// See Parse for the input format and error handling.
func ParseWithOptions(r io.Reader, opts ParseOptions) ([]*Goroutine, []error) {
	// funcTailInitialCap preallocates stack space for the argument suffix of a
	// function line so symbolized cgo frames avoid heap allocations on Go frames.
	const funcTailInitialCap = 256

	var (
		sc      = bufio.NewScanner(r)
		state   parserState
		lineNum int
		line    []byte

		goroutines  []*Goroutine
		errs        []error
		g           *Goroutine
		f           *Frame
		funcTailBuf [funcTailInitialCap]byte
		funcTail    []byte

		abortGoroutine = func(msg string) {
			err := fmt.Errorf(
				"%s on line %d: %q",
				msg,
				lineNum,
				line,
			)
			errs = append(errs, err)
			// An invalid header appends a nil g, which has nothing to keep.
			// Ancestors are not in goroutines, so mark the top-level entry.
			if top := goroutines[len(goroutines)-1]; opts.KeepIncomplete && top != nil {
				top.Incomplete = true
			} else {
				goroutines = goroutines[0 : len(goroutines)-1]
			}
			state = stateHeader
		}
	)

	if opts.MaxLineSize > 0 {
		sc.Buffer(nil, opts.MaxLineSize)
	}

	// This for loop implements a simple line based state machine for parsing
	// the goroutines dump. The state != stateHeader makes sure we handle an
	// unexpected EOF the same way we'd handle an empty line.
	for scanned := sc.Scan(); scanned || state != stateHeader; scanned = sc.Scan() {
		// Mark an open goroutine when the scanner stops with an error. Clean EOF
		// stays complete. Scan still returns buffered lines after a read error,
		// so sc.Err() alone does not mean that the scanner stopped.
		if opts.KeepIncomplete && !scanned && sc.Err() != nil {
			goroutines[len(goroutines)-1].Incomplete = true
		}
		line = sc.Bytes()
		lineNum++

	statemachine:
		switch state {
		case stateHeader, stateOriginatingFrom:
			// Ignore lines that don't look like goroutine headers. This helps with
			// leading/trailing whitespace but also in case we encountered an error
			// during the previous goroutine and need to seek to the beginning of the
			// next one.
			if state == stateHeader {
				if !bytes.HasPrefix(line, goroutinePrefix) {
					continue
				}
				g = parseGoroutineHeader(line[len(goroutinePrefix):])
				goroutines = append(goroutines, g)
			}
			if state == stateOriginatingFrom {
				if !bytes.HasSuffix(line, originatingFromSuffix) {
					abortGoroutine("invalid ancestor header")
					continue
				}
				ancestorID, err := strconv.Atoi(string(line[len(originatingFromPrefix) : len(line)-len(originatingFromSuffix)]))
				if err != nil {
					abortGoroutine(err.Error())
					continue
				}
				ancestorG := &Goroutine{ID: ancestorID}
				g.Ancestor = ancestorG
				g = ancestorG
			}

			state = stateStackFunc
			if g == nil {
				abortGoroutine("invalid goroutine header")
			}
		case stateStackFunc, stateCreatedByFunc:
			f = parseFunc(line, state)
			if f == nil {
				if bytes.HasSuffix(line, framesElidedSuffix) {
					g.FramesElided = true
					state = stateCreatedBy
					continue
				}
				if bytes.HasPrefix(line, originatingFromPrefix) {
					state = stateOriginatingFrom
					goto statemachine
				}
				if cgoF, needsLocation := parseCgoFunc(line); cgoF != nil {
					f = cgoF
					if needsLocation {
						state = stateCgoFile
					} else {
						g.Stack = append(g.Stack, f)
						state = stateCreatedBy
					}
					continue
				}
				abortGoroutine("invalid function call")
				continue
			}
			if state == stateStackFunc {
				funcTail = append(funcTailBuf[:0], line[len(f.Func):]...)
				state = stateStackFile
			} else {
				state = stateCreatedByFile
			}
		case stateCgoFile:
			if !parseCgoFile(line, f) {
				// Not a C frame: report the function line, as without C frame
				// support, then parse this line again.
				next := line
				line, lineNum = []byte(f.Func), lineNum-1
				abortGoroutine("invalid function call")
				line, lineNum = next, lineNum+1
				goto statemachine
			}
			g.Stack = append(g.Stack, f)
			state = stateCreatedBy
		case stateStackFile, stateCreatedByFile:
			ok, cgoOnlyPC := parseFileWithMeta(line, f)
			if !ok {
				if state == stateStackFile && parseCgoFile(line, f) {
					f.Func += string(funcTail)
					g.Stack = append(g.Stack, f)
					state = stateCreatedBy
					continue
				}
				abortGoroutine("invalid file:line ref")
				continue
			}
			if state == stateStackFile && cgoOnlyPC {
				f.Func += string(funcTail)
			}

			// Attach f only after parseFile succeeds so KeepIncomplete never keeps a half frame.
			if state == stateStackFile {
				g.Stack = append(g.Stack, f)
			} else {
				g.CreatedBy = f
			}
			state = stateCreatedBy
		case stateCreatedBy:
			if bytes.HasPrefix(line, createdByPrefix) {
				line = line[len(createdByPrefix):]
				state = stateCreatedByFunc
				goto statemachine
			} else if len(line) == 0 {
				state = stateHeader
			} else {
				state = stateStackFunc
				goto statemachine
			}
		}
	}

	if err := sc.Err(); err != nil {
		errs = append(errs, err)
	}
	return goroutines, errs
}

// nonGoFunc is the name that the runtime prints for a C frame without a symbol.
const nonGoFunc = "non-Go function"

var (
	goroutinePrefix       = []byte("goroutine ")
	createdByPrefix       = []byte("created by ")
	originatingFromPrefix = []byte("[originating from goroutine ")
	originatingFromSuffix = []byte("]:")
	framesElidedSuffix    = []byte("frames elided...")
	nonGoFuncAtPrefix     = []byte(nonGoFunc + " at pc=0x")
	offsetPrefix          = []byte("+0x")
	fpPrefix              = []byte("fp=0x")
	spPrefix              = []byte("sp=0x")
	cgoPCPrefix           = []byte("pc=0x")
)

var goroutineHeader = regexp.MustCompile(
	`^(\d+) [^[]*\[([^,\]{]+)(?:, (\d+) minutes)?(, locked to thread)?(?:, synctest bubble \d+)?(?: labels:\{.*\})?\](?: \{.*\})?:$`,
)

// parseGoroutineHeader parses a goroutine header line and returns a new
// Goroutine on success or nil on error. It expects the `goroutinePrefix` to
// be trimmed from the beginning of the line.
//
// Example Input:
// 1 [chan receive, 6883 minutes]:
// 1 gp=0xffffffffff m=0 mp=0xffffff [chan receive, 6883 minutes]:
// 1 [chan receive, synctest bubble 1]:
// 1 [chan receive labels:{"k": "v"}]:
// 1 [chan receive] {k: v}:
//
// Example Output:
// &Goroutine{ID: 1, State "chan receive", Waitduration: 6883*time.Minute}
func parseGoroutineHeader(line []byte) *Goroutine {
	// TODO(fg) would probably be faster if we didn't use a regexp for this, but
	// might be more hassle than its worth.
	m := goroutineHeader.FindSubmatch(line)
	if len(m) != 5 {
		return nil
	}
	var (
		id          = m[1]
		state       = m[2]
		waitminutes = m[3]
		locked      = m[4]

		g   = &Goroutine{State: string(state), LockedToThread: len(locked) > 0}
		err error
	)

	// regex currently sucks `abc minutes` into the state string if abc is
	// non-numeric, let's not consider this a valid goroutine.
	if strings.HasSuffix(g.State, " minutes") {
		return nil
	}
	if g.ID, err = strconv.Atoi(string(id)); err != nil {
		// should be impossible to end up here
		return nil
	}
	if len(waitminutes) > 0 {
		min, err := strconv.Atoi(string(waitminutes))
		if err != nil {
			// should be impossible to end up here
			return nil
		}
		g.Wait = time.Duration(min) * time.Minute
	}
	return g
}

// parseFunc parse a func call with potential argument addresses and returns a
// new Frame for it on success or nil on error.
//
// Example Input:
// runtime/pprof.writeGoroutineStacks(0x2b016e0, 0xc0995cafc0, 0xc00468e150, 0x0)
//
// Example Output:
// &Frame{Func: "runtime/pprof.writeGoroutineStacks"}
func parseFunc(line []byte, state parserState) *Frame {
	// createdBy func calls don't have trailing parens, just return them as-is.
	if state == stateCreatedByFunc {
		// go 1.21 changes the "created by" line to include the
		// goroutine which created the one whose stack is being printed,
		// e.g.
		//	created by main.main in goroutine 1
		// We are at the beginning of the function name, so we should
		// just show up to the first space which follows the end of the
		// function name.
		i := bytes.Index(line, []byte(" "))
		if i > 0 {
			return &Frame{Func: string(line[:i])}
		}
		return &Frame{Func: string(line)}
	}

	firstOpen := bytes.IndexByte(line, '(')
	if firstOpen < 0 || bytes.IndexByte(line[:firstOpen], ')') >= 0 {
		return nil
	}
	if firstOpen > 0 && line[len(line)-1] == ')' &&
		bytes.IndexByte(line[firstOpen+1:], '(') < 0 &&
		bytes.IndexByte(line[firstOpen+1:len(line)-1], ')') < 0 {
		return &Frame{Func: string(line[:firstOpen])}
	}

	openIndex := firstOpen
	depth := 1
	for i := firstOpen + 1; i < len(line); i++ {
		switch line[i] {
		case '(':
			if depth == 0 {
				openIndex = i
			}
			depth++
		case ')':
			if depth == 0 {
				return nil
			}
			depth--
		}
	}

	if depth != 0 || openIndex <= 0 {
		return nil
	}
	return &Frame{Func: string(line[0:openIndex])}
}

// parseCgoFunc recognizes C frame function lines without parentheses that the
// Go runtime prints around cgo calls, and returns the frame and whether the
// runtime prints a location line for it. It returns nil for lines with
// parentheses (such as Go frame lines).
func parseCgoFunc(line []byte) (*Frame, bool) {
	// Without a symbolizer, the runtime prints each C frame on one line.
	if bytes.HasPrefix(line, nonGoFuncAtPrefix) {
		return &Frame{Func: nonGoFunc}, false
	}
	if len(line) > 0 && line[0] != '\t' && bytes.IndexAny(line, "()") < 0 {
		return &Frame{Func: string(line)}, true
	}
	return nil, false
}

// parseCgoFile parses the location line of a symbolized C frame and updates f
// accordingly or returns false on error. The runtime prints the file and line
// only if the symbolizer gives them.
//
// Example Input:
// \t/tmp/crash.c:3 pc=0x484c34
// \tpc=0x484c34
//
// Example Update:
// &Frame{File: "/tmp/crash.c", Line: 3}
func parseCgoFile(line []byte, f *Frame) bool {
	if len(line) < 2 || line[0] != '\t' {
		return false
	}
	sp := bytes.LastIndexByte(line, ' ')
	var i int
	if sp < 0 {
		i = 1
	} else {
		i = sp + 1
	}
	if !bytes.HasPrefix(line[i:], cgoPCPrefix) || !isHex(line[i+len(cgoPCPrefix):]) {
		return false
	}
	if i == 1 {
		return true
	}
	var loc Frame
	if !parseFile(line[:i], &loc) {
		return false
	}
	if len("\t")+len(loc.File)+1+digitLen(loc.Line) != i-1 {
		return false
	}
	f.File, f.Line = loc.File, loc.Line
	return true
}

// parseFile parses a file line and updates f accordingly or returns false on
// error.
//
// Example Input:
// \t/root/go1.15.6.linux.amd64/src/net/http/server.go:2969 +0x36c
//
// Example Update:
// &Frame{File: "/root/go1.15.6.linux.amd64/src/net/http/server.go", Line: 2969}
//
// Note: The +0x36c is the relative pc offset from the function entry pc. It's
// omitted if it's 0.
func parseFile(line []byte, f *Frame) bool {
	ok, _ := parseFileWithMeta(line, f)
	return ok
}

// digitLen returns the decimal digit count of a non-negative line number.
func digitLen(n int) int {
	digits := 1
	for n >= 10 {
		n /= 10
		digits++
	}
	return digits
}

// parseFileWithMeta parses a file:line location and its trailing metadata.
// It returns (ok, cgoOnlyPC). cgoOnlyPC is true when the only metadata is a pc= token.
func parseFileWithMeta(line []byte, f *Frame) (bool, bool) {
	if len(line) < 2 || line[0] != '\t' {
		return false, false
	}
	line = line[1:]

	for i := 0; i < len(line); {
		colon := bytes.IndexByte(line[i:], ':')
		if colon < 0 {
			return false, false
		}
		fileEnd := i + colon
		j := fileEnd + 1
		if j >= len(line) || !isDigit(line[j]) {
			i = j
			continue
		}
		lineNum := int(line[j] - '0')
		j++
		overflow := false
		for j < len(line) && isDigit(line[j]) {
			if lineNum > (math.MaxInt-9)/10 {
				overflow = true
				for j < len(line) && isDigit(line[j]) {
					j++
				}
				break
			}
			lineNum = lineNum*10 + int(line[j]-'0')
			j++
		}
		if j == len(line) {
			if overflow {
				return false, false
			}
			f.File = string(line[:fileEnd])
			f.Line = lineNum
			return true, false
		}
		if line[j] == ' ' {
			if ok, cgoOnlyPC := onlyLocationMeta(line[j+1:]); ok {
				if overflow {
					return false, false
				}
				f.File = string(line[:fileEnd])
				f.Line = lineNum
				return true, cgoOnlyPC
			}
		}
		i = j
	}
	return false, false
}

// onlyLocationMeta reports whether rest contains only space-separated Go or cgo
// location metadata tokens, and whether the sole token is a pc= address.
func onlyLocationMeta(rest []byte) (bool, bool) {
	if len(rest) == 0 || (bytes.HasPrefix(rest, offsetPrefix) && isHex(rest[len(offsetPrefix):])) {
		return true, false
	}
	metaCount := 0
	lastWasPC := false
	i := 0
	for i < len(rest) {
		for i < len(rest) && rest[i] == ' ' {
			i++
		}
		if i == len(rest) {
			break
		}
		start := i
		for i < len(rest) && rest[i] != ' ' {
			i++
		}
		tok := rest[start:i]
		if !isLocationMeta(tok) {
			return false, false
		}
		metaCount++
		lastWasPC = bytes.HasPrefix(tok, cgoPCPrefix)
	}
	return true, metaCount == 1 && lastWasPC
}

// isLocationMeta reports whether tok is a runtime location metadata token
// (+0x..., fp=0x..., sp=0x..., or pc=0x...).
func isLocationMeta(tok []byte) bool {
	switch {
	case bytes.HasPrefix(tok, offsetPrefix):
		return isHex(tok[len(offsetPrefix):])
	case bytes.HasPrefix(tok, fpPrefix):
		return isHex(tok[len(fpPrefix):])
	case bytes.HasPrefix(tok, spPrefix):
		return isHex(tok[len(spPrefix):])
	case bytes.HasPrefix(tok, cgoPCPrefix):
		return isHex(tok[len(cgoPCPrefix):])
	default:
		return false
	}
}

func isHex(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if !isHexByte(c) {
			return false
		}
	}
	return true
}

func isHexByte(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// Goroutine represents a single goroutine and its stack after extracting it
// from the runtime.Stack() text format. See [1] for more info.
// [1] https://github.com/felixge/go-profiler-notes/blob/main/goroutine.md
type Goroutine struct {
	// ID is the goroutine id (aka `goid`).
	ID int
	// State is the `atomicstatus` of the goroutine, or if "waiting" the
	// `waitreason`.
	State string
	// Wait is the approximate duration a goroutine has been waiting or in a
	// syscall as determined by the first gc after the wait started. Aka
	// `waitsince`.
	Wait time.Duration
	// LockedToThread is true if the goroutine is locked by a thread, aka
	// `lockedm`.
	LockedToThread bool
	// Stack is the stack trace of the goroutine.
	Stack []*Frame
	// FramesElided is true if the stack trace contains a message indicating that
	// additional frames were elided. This happens when the stack depth exceeds
	// 100.
	FramesElided bool
	// Incomplete is true if the parser could not fully parse this goroutine.
	// Only ParseWithOptions with KeepIncomplete sets it, on the top-level
	// goroutine also when one of its ancestor blocks is cut (kept Ancestor
	// goroutines keep Incomplete false). A stack cut at a frame boundary or
	// inside its last line can still look complete.
	Incomplete bool `json:"Incomplete,omitempty"`
	// CreatedBy is the frame that created this goroutine, nil for main().
	CreatedBy *Frame
	// Ancestors are the Goroutines that created this goroutine.
	// See GODEBUG=tracebackancestors=n in https://pkg.go.dev/runtime.
	Ancestor *Goroutine `json:"Ancestor,omitempty"`
}

// Frame is a single call frame on the stack.
type Frame struct {
	// Func is the name of the function, including package name, e.g. "main.main"
	// or "net/http.(*Server).Serve".
	Func string
	// File is the absolute path of source file e.g.
	// "/go/src/example.org/example/main.go".
	File string
	// Line is the line number of inside of the source file that was active when
	// the sample was taken.
	Line int
}
