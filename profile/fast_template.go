package profile

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// compiledTmpl wraps a validated text/template alongside an optional fast
// reflection-free bytecode plan for common hammer template expressions.
type compiledTmpl struct {
	fast *fastTemplate
	std  *template.Template
}

type tmplOp uint8

const (
	opLiteral tmplOp = iota
	opUUID
	opSeq
	opNow
	opNowNano
	opRandInt
	opRandIntRange
	opRandString
	opPickOne
	opEnv
	opPickFile
	opNextFile
	opData
)

type tmplPart struct {
	op   tmplOp
	str  string
	args []string
	n    int
	lo   int
	hi   int
}

type fastTemplate struct {
	parts []tmplPart
}

func (ft *fastTemplate) execute(buf *bytes.Buffer, row map[string]string) error {
	var numBuf [24]byte
	for i := range ft.parts {
		p := &ft.parts[i]
		switch p.op {
		case opLiteral:
			buf.WriteString(p.str)
		case opUUID:
			var out [36]byte
			writeUUIDv4(&out)
			buf.Write(out[:])
		case opSeq:
			buf.Write(strconv.AppendInt(numBuf[:0], seqCounter.Add(1), 10))
		case opNow:
			buf.Write(strconv.AppendInt(numBuf[:0], time.Now().Unix(), 10))
		case opNowNano:
			buf.Write(strconv.AppendInt(numBuf[:0], time.Now().UnixNano(), 10))
		case opRandInt:
			if p.n <= 0 {
				return fmt.Errorf("randInt requires n > 0, got %d", p.n)
			}
			buf.Write(strconv.AppendInt(numBuf[:0], int64(rand.IntN(p.n)), 10))
		case opRandIntRange:
			if p.hi <= p.lo {
				return fmt.Errorf("randIntRange requires hi > lo, got [%d, %d)", p.lo, p.hi)
			}
			span := uint64(p.hi) - uint64(p.lo)
			v := int64(uint64(p.lo) + rand.Uint64N(span))
			buf.Write(strconv.AppendInt(numBuf[:0], v, 10))
		case opRandString:
			writeRandString(buf, p.n)
		case opPickOne:
			if len(p.args) > 0 {
				buf.WriteString(p.args[rand.IntN(len(p.args))])
			}
		case opEnv:
			buf.WriteString(os.Getenv(p.str))
		case opPickFile:
			lp, err := loadLinePool(p.str)
			if err != nil {
				return err
			}
			buf.WriteString(lp.lines[rand.IntN(len(lp.lines))])
		case opNextFile:
			lp, err := loadLinePool(p.str)
			if err != nil {
				return err
			}
			idx := (lp.next.Add(1) - 1) % uint64(len(lp.lines))
			buf.WriteString(lp.lines[idx])
		case opData:
			if row == nil {
				return fmt.Errorf("template uses data %q but no -data CSV file was provided", p.str)
			}
			v, ok := row[p.str]
			if !ok {
				return fmt.Errorf("CSV column %q not found", p.str)
			}
			buf.WriteString(v)
		}
	}
	return nil
}

func writeUUIDv4(out *[36]byte) {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], rand.Uint64())
	binary.LittleEndian.PutUint64(b[8:16], rand.Uint64())
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
}

func writeRandString(buf *bytes.Buffer, n int) {
	if n <= 0 {
		return
	}
	var chunk [64]byte
	for rem := n; rem > 0; {
		k := rem
		if k > len(chunk) {
			k = len(chunk)
		}
		for i := 0; i < k; i++ {
			chunk[i] = alnum[rand.IntN(len(alnum))]
		}
		buf.Write(chunk[:k])
		rem -= k
	}
}

// tryCompileFast compiles text into a reflection-free fastTemplate when every
// {{ ... }} action is a direct invocation of a built-in hammer helper. For any
// advanced text/template feature (trim markers, pipelines, conditionals, etc.)
// it returns nil so the caller seamlessly falls back to text/template.
func tryCompileFast(text string) *fastTemplate {
	var parts []tmplPart
	i := 0
	for i < len(text) {
		open := strings.Index(text[i:], "{{")
		if open < 0 {
			if i < len(text) {
				parts = append(parts, tmplPart{op: opLiteral, str: text[i:]})
			}
			break
		}
		if open > 0 {
			parts = append(parts, tmplPart{op: opLiteral, str: text[i : i+open]})
		}
		i += open + 2
		closeIdx := findActionEnd(text, i)
		if closeIdx < 0 {
			return nil
		}
		inner := text[i:closeIdx]
		part, ok := parseFastAction(inner)
		if !ok {
			return nil
		}
		parts = append(parts, part)
		i = closeIdx + 2
	}
	if len(parts) == 0 {
		return nil
	}
	return &fastTemplate{parts: parts}
}

// findActionEnd finds the closing "}}" of a template action starting at start,
// ignoring "}}" inside double-quoted or backtick string literals.
func findActionEnd(s string, start int) int {
	inDouble := false
	inRaw := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if ch == '\\' {
				i++
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inRaw {
			if ch == '`' {
				inRaw = false
			}
			continue
		}
		if ch == '"' {
			inDouble = true
			continue
		}
		if ch == '`' {
			inRaw = true
			continue
		}
		if ch == '}' && i+1 < len(s) && s[i+1] == '}' {
			return i
		}
	}
	return -1
}

type fastTokKind uint8

const (
	tokIdent fastTokKind = iota
	tokInt
	tokString
)

type fastTok struct {
	kind fastTokKind
	str  string
	num  int
}

func parseFastAction(inner string) (tmplPart, bool) {
	// Fall back to text/template for whitespace trim markers or comments.
	if strings.HasPrefix(inner, "-") || strings.HasSuffix(inner, "-") {
		return tmplPart{}, false
	}
	s := strings.TrimSpace(inner)
	if s == "" || strings.HasPrefix(s, "/*") {
		return tmplPart{}, false
	}
	toks, ok := lexFastAction(s)
	if !ok || len(toks) == 0 || toks[0].kind != tokIdent {
		return tmplPart{}, false
	}
	fn := toks[0].str
	args := toks[1:]

	switch fn {
	case "uuid":
		if len(args) == 0 {
			return tmplPart{op: opUUID}, true
		}
	case "seq":
		if len(args) == 0 {
			return tmplPart{op: opSeq}, true
		}
	case "now":
		if len(args) == 0 {
			return tmplPart{op: opNow}, true
		}
	case "nowNano":
		if len(args) == 0 {
			return tmplPart{op: opNowNano}, true
		}
	case "randInt":
		if len(args) == 1 && args[0].kind == tokInt {
			return tmplPart{op: opRandInt, n: args[0].num}, true
		}
	case "randIntRange":
		if len(args) == 2 && args[0].kind == tokInt && args[1].kind == tokInt {
			return tmplPart{op: opRandIntRange, lo: args[0].num, hi: args[1].num}, true
		}
	case "randString":
		if len(args) == 1 && args[0].kind == tokInt {
			return tmplPart{op: opRandString, n: args[0].num}, true
		}
	case "pickOne":
		vals := make([]string, len(args))
		for i, a := range args {
			if a.kind != tokString {
				return tmplPart{}, false
			}
			vals[i] = a.str
		}
		return tmplPart{op: opPickOne, args: vals}, true
	case "env":
		if len(args) == 1 && args[0].kind == tokString {
			return tmplPart{op: opEnv, str: args[0].str}, true
		}
	case "pickFile":
		if len(args) == 1 && args[0].kind == tokString {
			return tmplPart{op: opPickFile, str: args[0].str}, true
		}
	case "nextFile":
		if len(args) == 1 && args[0].kind == tokString {
			return tmplPart{op: opNextFile, str: args[0].str}, true
		}
	case "data":
		if len(args) == 1 && args[0].kind == tokString {
			return tmplPart{op: opData, str: args[0].str}, true
		}
	}
	return tmplPart{}, false
}

func lexFastAction(s string) ([]fastTok, bool) {
	var toks []fastTok
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		ch := s[i]
		switch {
		case ch == '"':
			j := i + 1
			for j < len(s) {
				if s[j] == '\\' {
					j += 2
					continue
				}
				if s[j] == '"' {
					break
				}
				j++
			}
			if j >= len(s) || s[j] != '"' {
				return nil, false
			}
			unq, err := strconv.Unquote(s[i : j+1])
			if err != nil {
				return nil, false
			}
			toks = append(toks, fastTok{kind: tokString, str: unq})
			i = j + 1
		case ch == '`':
			j := strings.IndexByte(s[i+1:], '`')
			if j < 0 {
				return nil, false
			}
			unq, err := strconv.Unquote(s[i : i+1+j+1])
			if err != nil {
				return nil, false
			}
			toks = append(toks, fastTok{kind: tokString, str: unq})
			i = i + 1 + j + 1
		case (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z'):
			j := i + 1
			for j < len(s) && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= '0' && s[j] <= '9') || s[j] == '_') {
				j++
			}
			toks = append(toks, fastTok{kind: tokIdent, str: s[i:j]})
			i = j
		case ch == '-' || (ch >= '0' && ch <= '9'):
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			// Require whitespace or end-of-action after integer (reject floats/hex/etc.).
			if j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\n' && s[j] != '\r' {
				return nil, false
			}
			n, err := strconv.Atoi(s[i:j])
			if err != nil {
				return nil, false
			}
			toks = append(toks, fastTok{kind: tokInt, num: n})
			i = j
		default:
			return nil, false
		}
	}
	return toks, true
}
