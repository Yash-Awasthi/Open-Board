package shellwrites

import (
	"regexp"
	"strings"
)

// token is a word, or an operator that ends or redirects a command.
type token struct {
	text string
	op   bool
	// list marks a PowerShell word joined to the one before by a comma.
	list bool
}

type lexer struct {
	src    []rune
	pos    int
	tokens []token
	word   strings.Builder
	inWord bool
	comma  bool
	// here holds the heredocs whose bodies start on the next line.
	here []heredoc
}

type heredoc struct {
	end  string
	tabs bool
}

func (l *lexer) at(i int) rune {
	if i >= 0 && i < len(l.src) {
		return l.src[i]
	}
	return 0
}

func (l *lexer) add(r ...rune) {
	l.inWord = true
	for _, c := range r {
		l.word.WriteRune(c)
	}
}

func (l *lexer) endWord() {
	if l.inWord {
		l.tokens = append(l.tokens, token{text: l.word.String(), list: l.comma})
		l.word.Reset()
		l.inWord, l.comma = false, false
	}
}

func (l *lexer) op(text string) {
	l.endWord()
	l.comma = false
	l.tokens = append(l.tokens, token{text: text, op: true})
}

// operator reads a run such as && or 2>&1's >&.
func (l *lexer) operator() {
	start := l.pos
	for l.pos < len(l.src) && strings.ContainsRune(";&|<>", l.src[l.pos]) {
		l.pos++
	}
	l.op(string(l.src[start:l.pos]))
}

func (l *lexer) skipLine() {
	for l.pos < len(l.src) && l.src[l.pos] != '\n' {
		l.pos++
	}
}

// lexPOSIX splits a sh or bash command. A quote nobody closed ends with the
// command, so what stands before it still counts.
func lexPOSIX(command string) []token {
	l := &lexer{src: []rune(command)}
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == '\n':
			l.op("\n")
			l.pos++
			l.skipHeredocs()
			continue
		case c == ' ' || c == '\t' || c == '\r':
			l.endWord()
		case c == '\\':
			l.pos++
			if next := l.at(l.pos); next != 0 && next != '\n' {
				l.add(next)
			}
		case c == '\'':
			l.add()
			for l.pos++; l.pos < len(l.src) && l.src[l.pos] != '\''; l.pos++ {
				l.add(l.src[l.pos])
			}
		case c == '$' && l.at(l.pos+1) == '\'': // here \' does not end the string
			l.add()
			for l.pos += 2; l.pos < len(l.src) && l.src[l.pos] != '\''; l.pos++ {
				if l.src[l.pos] == '\\' {
					l.pos++
				}
				l.add(l.at(l.pos))
			}
		case c == '"':
			l.add()
			for l.pos++; l.pos < len(l.src) && l.src[l.pos] != '"'; l.pos++ {
				if l.src[l.pos] == '\\' && strings.ContainsRune("\"\\$`\n", l.at(l.pos+1)) {
					l.pos++
				}
				l.add(l.at(l.pos))
			}
		case c == '#' && !l.inWord:
			l.skipLine()
			continue
		case c == '(' || c == ')':
			l.op(string(c))
		case strings.ContainsRune(";&|<>", c):
			l.operator()
			if op := l.tokens[len(l.tokens)-1].text; op == "<<" {
				l.openHeredoc()
			}
			continue
		default:
			l.add(c)
		}
		l.pos++
	}
	l.endWord()
	return l.tokens
}

var heredocEnd = regexp.MustCompile(`^(-?)[ \t]*(?:'([^'\n]+)'|"([^"\n]+)"|\\?([^\s;&|<>()'"]+))`)

func (l *lexer) openHeredoc() {
	m := heredocEnd.FindStringSubmatch(string(l.src[l.pos:min(len(l.src), l.pos+200)]))
	if m == nil {
		return
	}
	l.pos += len([]rune(m[0]))
	l.tokens = append(l.tokens, token{text: m[0]}) // what an input operator reads
	l.here = append(l.here, heredoc{end: m[2] + m[3] + m[4], tabs: m[1] != ""})
}

// skipHeredocs moves past text that is data. One without its end is read as
// commands, as nothing says where the data stops.
func (l *lexer) skipHeredocs() {
	for _, h := range l.here {
		for pos := l.pos; pos < len(l.src); {
			end := pos
			for end < len(l.src) && l.src[end] != '\n' {
				end++
			}
			line := strings.TrimSuffix(string(l.src[pos:end]), "\r")
			if h.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			pos = end + 1
			if line == h.end {
				l.pos = min(pos, len(l.src))
				break
			}
		}
	}
	l.here = nil
}

const (
	singleQuotes = "'\u2018\u2019\u201a\u201b"
	doubleQuotes = "\"\u201c\u201d\u201e"
)

// lexPowerShell splits a PowerShell command. Braces and parentheses end a
// command, so that one inside a block is seen.
func lexPowerShell(command string) []token {
	l := &lexer{src: []rune(command)}
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			l.endWord()
		case c == '`':
			l.pos++
			next := l.at(l.pos)
			if next == '\r' {
				l.pos++
				next = l.at(l.pos)
			}
			if next != 0 && next != '\n' {
				l.add(next)
			}
		case c == '@' && l.hereString():
			continue
		case strings.ContainsRune(singleQuotes+doubleQuotes, c):
			l.add()
			l.quoted(strings.ContainsRune(singleQuotes, c))
			continue
		case c == '<' && l.at(l.pos+1) == '#':
			l.endWord()
			for l.pos += 2; l.pos < len(l.src) && (l.src[l.pos] != '#' || l.at(l.pos+1) != '>'); l.pos++ {
			}
			l.pos++
		case c == '#' && !l.inWord:
			l.skipLine()
			continue
		case c == ',':
			l.endWord()
			l.comma = true
		case c == '\n' && l.comma: // a list goes on after its comma
		case strings.ContainsRune("\n(){}", c):
			l.op(string(c))
		case strings.ContainsRune(";&|<>", c):
			l.operator()
			continue
		default:
			l.add(c)
		}
		l.pos++
	}
	l.endWord()
	return l.tokens
}

// quoted reads the string at pos. A doubled quote stands for itself.
func (l *lexer) quoted(single bool) {
	quotes := doubleQuotes
	if single {
		quotes = singleQuotes
	}
	depth := 0 // of $( ), whose own quotes do not end the string
	for l.pos++; l.pos < len(l.src); l.pos++ {
		c := l.src[l.pos]
		switch {
		case !single && c == '`':
			l.pos++
			l.add(l.at(l.pos))
			continue
		case !single && c == '$' && l.at(l.pos+1) == '(':
			depth++
			l.pos++
			l.add('$')
		case depth > 0 && c == '(':
			depth++
		case depth > 0 && c == ')':
			depth--
		case depth == 0 && strings.ContainsRune(quotes, c):
			if l.pos++; l.pos >= len(l.src) || !strings.ContainsRune(quotes, l.src[l.pos]) {
				return
			}
		}
		l.add(l.src[l.pos])
	}
}

// hereString reads @' ... '@ or its double-quoted form as one word.
func (l *lexer) hereString() bool {
	quote := l.at(l.pos + 1)
	if quote != '\'' && quote != '"' {
		return false
	}
	body := l.pos + 2
	for l.at(body) == ' ' || l.at(body) == '\r' {
		body++
	}
	if l.at(body) != '\n' {
		return false
	}
	l.add()
	for i := body; i < len(l.src); i++ {
		if l.src[i] == '\n' && l.at(i+1) == quote && l.at(i+2) == '@' {
			l.pos = i + 3
			return true
		}
		l.add(l.src[i])
	}
	l.pos = len(l.src)
	return true
}
