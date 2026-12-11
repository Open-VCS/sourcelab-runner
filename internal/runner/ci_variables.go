package runner

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	ciVariablesV1               = 1
	maxCIVariables              = 64
	maxCIVariableBytes          = 8 << 10
	maxCIVariablesBytes         = 32 << 10
	maxVariableCheckoutResponse = 256 << 10
)

type ciVariable struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Kind  string `json:"kind"`
	Mask  bool   `json:"mask"`
}

func (v *ciVariable) UnmarshalJSON(raw []byte) error {
	var fields struct {
		Key   *string `json:"key"`
		Value *string `json:"value"`
		Kind  *string `json:"kind"`
		Mask  *bool   `json:"mask"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil || fields.Key == nil || fields.Value == nil || fields.Kind == nil || fields.Mask == nil {
		return errors.New("invalid leased CI variable payload")
	}
	*v = ciVariable{Key: *fields.Key, Value: *fields.Value, Kind: *fields.Kind, Mask: *fields.Mask}
	return nil
}

var ciVariableName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

// Reserved environment names protect the bootstrap, operator-owned identity,
// command discovery and runtime loader. The server applies this same policy;
// this check also contains bad responses from old/misconfigured instances.
func ciVariableKeyAllowed(key string) bool {
	if !ciVariableName.MatchString(key) {
		return false
	}
	for _, prefix := range []string{"SOURCELAB_", "CI_", "LORE_", "LD_", "BASH_FUNC_"} {
		if strings.HasPrefix(key, prefix) {
			return false
		}
	}
	switch key {
	case "PATH", "HOME", "IFS", "ENV", "BASH_ENV", "CDPATH", "SHELLOPTS", "BASHOPTS", "PS4", "TMPDIR", "PWD", "OLDPWD":
		return false
	}
	return true
}

func validateCIVariables(input []ciVariable) error {
	const problem = "invalid leased CI variable payload"
	if len(input) > maxCIVariables {
		return errors.New(problem)
	}
	total := 0
	keys := make(map[string]bool, len(input))
	for _, variable := range input {
		if !ciVariableKeyAllowed(variable.Key) || keys[variable.Key] ||
			(variable.Kind != "variable" && variable.Kind != "file") ||
			len(variable.Value) > maxCIVariableBytes ||
			!utf8.ValidString(variable.Value) || strings.ContainsRune(variable.Value, 0) ||
			(variable.Mask && len(variable.Value) < 8) {
			return errors.New(problem)
		}
		keys[variable.Key] = true
		total += len(variable.Key) + len(variable.Value)
	}
	if total > maxCIVariablesBytes {
		return errors.New(problem)
	}
	return nil
}

// CI values are transmitted only on the container's stdin, not through Docker
// command arguments, daemon-visible Config.Env, a bind mount or runner receipts.
// The sh bootstrap does not eval values. A sentinel preserves trailing newlines;
// base64 framing also supports empty strings and embedded line breaks exactly.
func encodeCIVariables(variables []ciVariable) io.Reader {
	var wire bytes.Buffer
	wire.WriteString(strconv.Itoa(len(variables)))
	wire.WriteByte('\n')
	for _, variable := range variables {
		wire.WriteString(variable.Kind + "\n" + variable.Key + "\n")
		wire.WriteString(base64.StdEncoding.EncodeToString([]byte(variable.Value)))
		wire.WriteByte('\n')
	}
	return &wire
}

const dockerVariableBootstrap = `
umask 077
sl_var_count=0
IFS= read -r sl_var_count || exit 124
case "$sl_var_count" in ''|*[!0-9]*) exit 124 ;; esac
sl_var_dir=
while [ "$sl_var_count" -gt 0 ]; do
  IFS= read -r sl_var_kind && IFS= read -r sl_var_key && IFS= read -r sl_var_encoded || exit 124
  case "$sl_var_kind" in
    file)
      if [ -z "$sl_var_dir" ]; then
        sl_var_dir=$(mktemp -d /tmp/.sourcelab-vars.XXXXXXXX) || exit 124
      fi
      sl_var_value="$sl_var_dir/$sl_var_key"
      printf "%s" "$sl_var_encoded" | base64 -d > "$sl_var_value" || exit 124
      ;;
    variable)
      sl_var_value=$(printf "%s" "$sl_var_encoded" | base64 -d && printf .) || exit 124
      sl_var_value=${sl_var_value%.}
      ;;
    *) exit 124 ;;
  esac
  export "$sl_var_key=$sl_var_value"
  sl_var_count=$((sl_var_count - 1))
done
unset sl_var_count sl_var_dir sl_var_kind sl_var_key sl_var_encoded sl_var_value
exec </dev/null
# Restore the ordinary build umask, after creating private file variables.
umask 022
`

type redactionNode struct {
	next         map[byte]int
	fail, length int
}

// A bounded streaming Aho–Corasick matcher redacts exact values regardless of
// write boundaries, before the underlying log sees a byte. The ring delays
// emission by one longest-pattern window. Compared with rescanning every
// suffix, the failure transitions also bound work for adversarial repetitive
// output with long, common prefixes.
type maskedLog struct {
	mu                                 sync.Mutex
	out                                io.Writer
	trie                               []redactionNode
	state, max, read, flush, maskUntil int
	ring                               []byte
	end                                []int
	inMask, closed                     bool
}

func newMaskedLog(out io.Writer, variables []ciVariable) *maskedLog {
	m := &maskedLog{out: out, trie: []redactionNode{{}}}
	add := func(value string) {
		if value == "" {
			return
		}
		m.max = max(m.max, len(value))
		state := 0
		for i := range len(value) {
			if next, exists := m.trie[state].next[value[i]]; exists {
				state = next
				continue
			}
			next := len(m.trie)
			if m.trie[state].next == nil {
				m.trie[state].next = make(map[byte]int)
			}
			m.trie[state].next[value[i]] = next
			m.trie = append(m.trie, redactionNode{})
			state = next
		}
		m.trie[state].length = len(value)
	}
	for _, variable := range variables {
		if variable.Mask {
			add(variable.Value)
			// File tools commonly emit one line at a time or strip the final
			// newline. Treat each nonempty intact line as a mask too.
			if strings.Contains(variable.Value, "\n") {
				for _, line := range strings.Split(variable.Value, "\n") {
					add(strings.TrimSuffix(line, "\r"))
				}
			}
		}
	}
	var frontier []int
	for _, next := range m.trie[0].next {
		frontier = append(frontier, next)
	}
	for i := 0; i < len(frontier); i++ {
		parent := frontier[i]
		for char, next := range m.trie[parent].next {
			failure := m.transition(m.trie[parent].fail, char)
			m.trie[next].fail = failure
			m.trie[next].length = max(m.trie[next].length, m.trie[failure].length)
			frontier = append(frontier, next)
		}
	}
	m.ring, m.end = make([]byte, m.max+1), make([]int, m.max+1)
	return m
}

func (m *maskedLog) transition(state int, char byte) int {
	for {
		if next, exists := m.trie[state].next[char]; exists {
			return next
		}
		if state == 0 {
			return 0
		}
		state = m.trie[state].fail
	}
}

func (m *maskedLog) emit(out *bytes.Buffer) {
	index := m.flush % len(m.ring)
	m.maskUntil = max(m.maskUntil, m.end[index])
	m.end[index] = 0
	masked := m.flush < m.maskUntil
	if masked && !m.inMask {
		out.WriteString("[MASKED]")
	} else if !masked {
		out.WriteByte(m.ring[index])
	}
	m.inMask = masked
	m.flush++
}

func (m *maskedLog) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, io.ErrClosedPipe
	}
	if m.max == 0 {
		return m.out.Write(p)
	}
	var safe bytes.Buffer
	for _, char := range p {
		m.ring[m.read%len(m.ring)] = char
		m.read++
		m.state = m.transition(m.state, char)
		if length := m.trie[m.state].length; length > 0 {
			start := (m.read - length) % len(m.ring)
			m.end[start] = max(m.end[start], m.read)
		}
		if m.read-m.flush >= len(m.ring) {
			m.emit(&safe)
		}
	}
	_, err := m.out.Write(safe.Bytes())
	return len(p), err
}

func (m *maskedLog) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	var safe bytes.Buffer
	for m.flush < m.read {
		m.emit(&safe)
	}
	_, err := m.out.Write(safe.Bytes())
	return err
}
