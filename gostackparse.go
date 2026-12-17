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
	"strconv"
	"sync"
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

		goroutines      []*Goroutine
		errs            []error
		g               *Goroutine
		f               *Frame
		funcTailBuf     [funcTailInitialCap]byte
		funcTail        []byte
		stackScratchBuf [32]*Frame
		curStack        = stackScratchBuf[:0]
		gArena          = slabArena[Goroutine]{nextChunk: 1, growChunk: 8, maxChunk: 128}
		fArena          = slabArena[Frame]{nextChunk: 8, growChunk: 16, maxChunk: 256}
		stackArena      framePtrArena
		intern          stringInterner

		flushStack = func() {
			if len(curStack) > 0 && g != nil {
				g.Stack = stackArena.copy(curStack)
				curStack = curStack[:0]
			}
		}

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
				flushStack()
				top.Incomplete = true
			} else {
				curStack = curStack[:0]
				goroutines = goroutines[0 : len(goroutines)-1]
			}
			state = stateHeader
		}
	)

	bufPtr := scanBufPool.Get().(*[]byte)
	defer scanBufPool.Put(bufPtr)
	scanBuf := *bufPtr
	maxLineSize := bufio.MaxScanTokenSize
	if opts.MaxLineSize > 0 {
		maxLineSize = opts.MaxLineSize
		if maxLineSize < len(scanBuf) {
			scanBuf = scanBuf[:maxLineSize:maxLineSize]
		}
	}
	sc.Buffer(scanBuf, maxLineSize)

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
				id, gState, wait, locked, ok := parseGoroutineHeaderRaw(line[len(goroutinePrefix):])
				if ok {
					g = gArena.alloc()
					g.ID = id
					g.State = internState(gState, &intern)
					g.Wait = wait
					g.LockedToThread = locked
				} else {
					g = nil
				}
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
				flushStack()
				ancestorG := gArena.alloc()
				ancestorG.ID = ancestorID
				g.Ancestor = ancestorG
				g = ancestorG
			}

			state = stateStackFunc
			if g == nil {
				abortGoroutine("invalid goroutine header")
			}
		case stateStackFunc, stateCreatedByFunc:
			funcName, ok := parseFuncName(line, state)
			if !ok {
				if bytes.HasSuffix(line, framesElidedSuffix) {
					g.FramesElided = true
					state = stateCreatedBy
					continue
				}
				if bytes.HasPrefix(line, originatingFromPrefix) {
					state = stateOriginatingFrom
					goto statemachine
				}
				if cgoFunc, needsLocation, cgoOK := parseCgoFuncName(line); cgoOK {
					f = fArena.alloc()
					if needsLocation {
						f.Func = intern.internFunc(cgoFunc)
						state = stateCgoFile
					} else {
						f.Func = nonGoFunc
						curStack = append(curStack, f)
						state = stateCreatedBy
					}
					continue
				}
				abortGoroutine("invalid function call")
				continue
			}
			f = fArena.alloc()
			f.Func = intern.internFunc(funcName)
			if state == stateStackFunc {
				funcTail = append(funcTailBuf[:0], line[len(funcName):]...)
				state = stateStackFile
			} else {
				state = stateCreatedByFile
			}
		case stateCgoFile:
			if !parseCgoFileIntern(line, f, &intern) {
				// Not a C frame: report the function line, as without C frame
				// support, then parse this line again.
				next := line
				line, lineNum = []byte(f.Func), lineNum-1
				abortGoroutine("invalid function call")
				line, lineNum = next, lineNum+1
				goto statemachine
			}
			curStack = append(curStack, f)
			state = stateCreatedBy
		case stateStackFile, stateCreatedByFile:
			file, lineNo, cgoOnlyPC, ok := parseFileLocation(line)
			if !ok {
				if state == stateStackFile && parseCgoFileIntern(line, f, &intern) {
					f.Func += string(funcTail)
					curStack = append(curStack, f)
					state = stateCreatedBy
					continue
				}
				abortGoroutine("invalid file:line ref")
				continue
			}
			f.File = intern.internFile(file)
			f.Line = lineNo
			if state == stateStackFile && cgoOnlyPC {
				f.Func += string(funcTail)
			}

			// Attach f only after parseFile succeeds so KeepIncomplete never keeps a half frame.
			if state == stateStackFile {
				curStack = append(curStack, f)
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
				flushStack()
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

const (
	defaultScanBufSize = 4096
	internMapThreshold = 12
	internMaxLen       = 512
)

var scanBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, defaultScanBufSize)
		return &b
	},
}

type slabArena[T any] struct {
	buf       []T
	nextChunk int
	growChunk int
	maxChunk  int
}

func (a *slabArena[T]) alloc() *T {
	if len(a.buf) == 0 {
		n := a.nextChunk
		if a.growChunk > 0 {
			a.nextChunk = a.growChunk
			a.growChunk = 0
		} else if n < a.maxChunk {
			a.nextChunk = n * 2
		}
		a.buf = make([]T, n)
	}
	v := &a.buf[0]
	a.buf = a.buf[1:]
	return v
}

type framePtrArena struct {
	buf       []*Frame
	nextChunk int
}

func (a *framePtrArena) copy(src []*Frame) []*Frame {
	n := len(src)
	if n == 0 {
		return nil
	}
	if n > len(a.buf) {
		chunk := a.nextChunk
		if chunk == 0 {
			chunk = 8
			a.nextChunk = 16
		} else if chunk < 512 {
			a.nextChunk = chunk * 2
		}
		if n > chunk {
			out := make([]*Frame, n)
			copy(out, src)
			return out
		}
		a.buf = make([]*Frame, chunk)
	}
	out := a.buf[:n:n]
	copy(out, src)
	a.buf = a.buf[n:]
	return out
}

type stringInterner struct {
	lastFunc  string
	lastFile  string
	lastState string
	misses    int
	m         map[string]string
}

func (si *stringInterner) internFunc(b []byte) string {
	return si.intern(b, &si.lastFunc)
}

func (si *stringInterner) internFile(b []byte) string {
	return si.intern(b, &si.lastFile)
}

func (si *stringInterner) internState(b []byte) string {
	return si.intern(b, &si.lastState)
}

func (si *stringInterner) intern(b []byte, last *string) string {
	if len(b) == 0 {
		return ""
	}
	if string(b) == *last {
		return *last
	}
	s := si.lookupOrInsert(b)
	*last = s
	return s
}

func (si *stringInterner) lookupOrInsert(b []byte) string {
	if len(b) > internMaxLen {
		return string(b)
	}
	if si.m == nil {
		si.misses++
		if si.misses < internMapThreshold {
			return string(b)
		}
		si.m = make(map[string]string, 32)
	}
	if s, ok := si.m[string(b)]; ok {
		return s
	}
	s := string(b)
	si.m[s] = s
	return s
}

func internState(b []byte, intern *stringInterner) string {
	switch string(b) {
	case "running":
		return "running"
	case "runnable":
		return "runnable"
	case "chan receive":
		return "chan receive"
	case "chan send":
		return "chan send"
	case "select":
		return "select"
	case "sleep":
		return "sleep"
	case "IO wait":
		return "IO wait"
	case "syscall":
		return "syscall"
	case "semacquire":
		return "semacquire"
	case "sync.Mutex.Lock":
		return "sync.Mutex.Lock"
	case "sync.Cond.Wait":
		return "sync.Cond.Wait"
	case "sync.WaitGroup.Wait":
		return "sync.WaitGroup.Wait"
	case "GC sweep wait":
		return "GC sweep wait"
	case "GC scavenge wait":
		return "GC scavenge wait"
	case "GC worker (idle)":
		return "GC worker (idle)"
	case "finalizer wait":
		return "finalizer wait"
	case "force gc (idle)":
		return "force gc (idle)"
	case "chan receive (durable)":
		return "chan receive (durable)"
	}
	if intern != nil {
		return intern.internState(b)
	}
	return string(b)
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
	minutesSuffix         = []byte(" minutes")
	lockedToThreadBytes   = []byte(", locked to thread")
	synctestPrefix        = []byte(", synctest bubble ")
	labelsPrefix          = []byte(" labels:{")
	labelsStateSuffix     = []byte(" labels:")
	labelsCloseOpen       = []byte("}] {")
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
	id, state, wait, locked, ok := parseGoroutineHeaderRaw(line)
	if !ok {
		return nil
	}
	return &Goroutine{
		ID:             id,
		State:          internState(state, nil),
		Wait:           wait,
		LockedToThread: locked,
	}
}

func parseGoroutineHeaderRaw(line []byte) (id int, state []byte, wait time.Duration, locked bool, ok bool) {
	if len(line) < 6 || line[len(line)-1] != ':' {
		return 0, nil, 0, false, false
	}
	line = line[:len(line)-1]

	digits := countDigits(line)
	if digits == 0 || digits >= len(line) || line[digits] != ' ' {
		return 0, nil, 0, false, false
	}
	id, ok = parsePositiveInt(line[:digits])
	if !ok {
		return 0, nil, 0, false, false
	}

	rest := line[digits+1:]
	openBracket := bytes.IndexByte(rest, '[')
	if openBracket < 0 {
		return 0, nil, 0, false, false
	}
	rest = rest[openBracket+1:]

	stateEnd := scanHeaderState(rest)
	if stateEnd == 0 || stateEnd >= len(rest) {
		return 0, nil, 0, false, false
	}
	state = rest[:stateEnd]
	rest = rest[stateEnd:]
	if rest[0] == '{' {
		if !bytes.HasSuffix(state, labelsStateSuffix) || len(state) == len(labelsStateSuffix) {
			return 0, nil, 0, false, false
		}
		state = state[:len(state)-len(labelsStateSuffix)]
		if bytes.HasSuffix(state, minutesSuffix) || !validLabelsTail(rest[1:]) {
			return 0, nil, 0, false, false
		}
		return id, state, 0, false, true
	}
	if bytes.HasSuffix(state, minutesSuffix) {
		return 0, nil, 0, false, false
	}

	wait, locked, ok = parseHeaderOptions(rest)
	if !ok {
		return 0, nil, 0, false, false
	}
	return id, state, wait, locked, true
}

func scanHeaderState(b []byte) int {
	for i, c := range b {
		if c == ',' || c == ']' || c == '{' {
			return i
		}
	}
	return len(b)
}

func countDigits(b []byte) int {
	i := 0
	for i < len(b) && isDigit(b[i]) {
		i++
	}
	return i
}

func parseHeaderOptions(rest []byte) (wait time.Duration, locked bool, ok bool) {
	if len(rest) > 2 && rest[0] == ',' && rest[1] == ' ' {
		if n := countDigits(rest[2:]); n > 0 && bytes.HasPrefix(rest[2+n:], minutesSuffix) {
			min, valid := parsePositiveInt(rest[2 : 2+n])
			if !valid {
				return 0, false, false
			}
			wait = time.Duration(min) * time.Minute
			rest = rest[2+n+len(minutesSuffix):]
		}
	}

	if bytes.HasPrefix(rest, lockedToThreadBytes) {
		locked = true
		rest = rest[len(lockedToThreadBytes):]
	}

	if bytes.HasPrefix(rest, synctestPrefix) {
		if n := countDigits(rest[len(synctestPrefix):]); n > 0 {
			rest = rest[len(synctestPrefix)+n:]
		}
	}

	if bytes.HasPrefix(rest, labelsPrefix) {
		return wait, locked, validLabelsTail(rest[len(labelsPrefix):])
	}
	if len(rest) == 0 || rest[0] != ']' {
		return 0, false, false
	}
	rest = rest[1:]
	if len(rest) == 0 {
		return wait, locked, true
	}
	if len(rest) >= 3 && rest[0] == ' ' && rest[1] == '{' && rest[len(rest)-1] == '}' && bytes.IndexByte(rest, '\n') < 0 {
		return wait, locked, true
	}
	return 0, false, false
}

func validLabelsTail(rest []byte) bool {
	if bytes.IndexByte(rest, '\n') >= 0 {
		return false
	}
	if len(rest) >= 2 && rest[len(rest)-2] == '}' && rest[len(rest)-1] == ']' {
		return true
	}
	if len(rest) >= 5 && rest[len(rest)-1] == '}' && bytes.Contains(rest[:len(rest)-1], labelsCloseOpen) {
		return true
	}
	return false
}

func parsePositiveInt(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	n := 0
	for _, c := range b {
		if !isDigit(c) {
			return 0, false
		}
		d := int(c - '0')
		if n > (math.MaxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func parseFuncName(line []byte, state parserState) ([]byte, bool) {
	// createdBy func calls don't have trailing parens, just return them as-is.
	if state == stateCreatedByFunc {
		// go 1.21 changes the "created by" line to include the
		// goroutine which created the one whose stack is being printed,
		// e.g.
		//	created by main.main in goroutine 1
		// We are at the beginning of the function name, so we should
		// just show up to the first space which follows the end of the
		// function name.
		if i := bytes.IndexByte(line, ' '); i > 0 {
			return line[:i], true
		}
		return line, true
	}

	firstOpen := bytes.IndexByte(line, '(')
	if firstOpen < 0 || bytes.IndexByte(line[:firstOpen], ')') >= 0 {
		return nil, false
	}
	if firstOpen > 0 && line[len(line)-1] == ')' &&
		bytes.IndexByte(line[firstOpen+1:], '(') < 0 &&
		bytes.IndexByte(line[firstOpen+1:len(line)-1], ')') < 0 {
		return line[:firstOpen], true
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
				return nil, false
			}
			depth--
		}
	}

	if depth != 0 || openIndex <= 0 {
		return nil, false
	}
	return line[:openIndex], true
}

func parseCgoFuncName(line []byte) ([]byte, bool, bool) {
	// Without a symbolizer, the runtime prints each C frame on one line.
	if bytes.HasPrefix(line, nonGoFuncAtPrefix) {
		return nil, false, true
	}
	if len(line) > 0 && line[0] != '\t' && bytes.IndexAny(line, "()") < 0 {
		return line, true, true
	}
	return nil, false, false
}

func parseCgoFileIntern(line []byte, f *Frame, intern *stringInterner) bool {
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
	file, lineNo, _, ok := parseFileLocation(line[:i])
	if !ok {
		return false
	}
	if len("\t")+len(file)+1+digitLen(lineNo) != i-1 {
		return false
	}
	f.File = intern.internFile(file)
	f.Line = lineNo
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
	file, lineNo, _, ok := parseFileLocation(line)
	if !ok {
		return false
	}
	f.File = string(file)
	f.Line = lineNo
	return true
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

func parseFileLocation(line []byte) ([]byte, int, bool, bool) {
	if len(line) < 2 || line[0] != '\t' {
		return nil, 0, false, false
	}
	line = line[1:]

	for i := 0; i < len(line); {
		colon := bytes.IndexByte(line[i:], ':')
		if colon < 0 {
			return nil, 0, false, false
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
				return nil, 0, false, false
			}
			return line[:fileEnd], lineNum, false, true
		}
		if line[j] == ' ' {
			if ok, cgoOnlyPC := onlyLocationMeta(line[j+1:]); ok {
				if overflow {
					return nil, 0, false, false
				}
				return line[:fileEnd], lineNum, cgoOnlyPC, true
			}
		}
		i = j
	}
	return nil, 0, false, false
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
