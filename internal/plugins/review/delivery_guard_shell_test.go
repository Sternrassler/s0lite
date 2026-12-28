package review

import (
	"strings"
	"sync/atomic"
	"testing"
)

func TestDeliveryGuardShellBuiltinsAndLoopVarProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	evilDir := t.TempDir()
	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// read
		{name: "read HOME", cmd: "read HOME <<< " + evilDir, want: "HOME"},
		{name: "read -r XDG_CONFIG_HOME", cmd: "read -r XDG_CONFIG_HOME <<< " + evilDir, want: "XDG_CONFIG_HOME"},
		{name: "read multiple vars with PATH", cmd: `read -r foo PATH <<< "a ` + evilDir + `"`, want: "PATH"},
		{name: "read GIT_CONFIG_GLOBAL", cmd: "read -r GIT_CONFIG_GLOBAL <<< " + evilDir, want: "GIT_CONFIG_GLOBAL"},
		{name: "read -a HOME", cmd: "read -a HOME <<< " + evilDir, want: "HOME"},
		{name: "read -ra HOME", cmd: "read -ra HOME <<< " + evilDir, want: "HOME"},
		{name: "read -aHOME glued", cmd: "read -aHOME <<< " + evilDir, want: "HOME"},
		{name: "read -- HOME", cmd: "read -- HOME <<< " + evilDir, want: "HOME"},
		{name: "read HOME array element", cmd: "read 'HOME[0]' <<< " + evilDir, want: "HOME"},
		{name: "read dynamic var", cmd: `read "$VAR" <<< ` + evilDir, want: "dynamisch"},
		{name: "read -a dynamic var", cmd: `read -a "$VAR" <<< ` + evilDir, want: "dynamische"},
		{name: "builtin read HOME", cmd: "builtin read HOME <<< " + evilDir, want: "HOME"},

		// printf -v
		{name: "printf -v HOME", cmd: "printf -v HOME %s " + evilDir, want: "HOME"},
		{name: "printf -vHOME glued", cmd: "printf -vHOME %s " + evilDir, want: "HOME"},
		{name: "printf -v XDG_CONFIG_HOME", cmd: "printf -v XDG_CONFIG_HOME %s " + evilDir, want: "XDG_CONFIG_HOME"},
		{name: "printf -v PATH", cmd: "printf -v PATH %s " + evilDir, want: "PATH"},
		{name: "printf -v GIT_CONFIG_GLOBAL", cmd: "printf -v GIT_CONFIG_GLOBAL %s " + evilDir, want: "GIT_CONFIG_GLOBAL"},
		{name: "printf -v HOME array element", cmd: "printf -v 'HOME[0]' %s " + evilDir, want: "HOME"},
		{name: "printf -v dynamic var", cmd: `printf -v "$VAR" %s ` + evilDir, want: "dynamische"},
		{name: "printf -v glued dynamic var", cmd: `printf -v"$VAR" %s ` + evilDir, want: "dynamische"},
		{name: "printf -v brace dynamic var", cmd: `printf -v${VAR} %s ` + evilDir, want: "dynamische"},
		{name: "printf dynamic flag HOME", cmd: `printf "$OPT" HOME %s ` + evilDir, want: "dynamischer"},
		{name: "printf dynamic glued opt", cmd: `printf "$OPT" /x`, want: "dynamischer"},
		{name: "printf unquoted dynamic opt", cmd: `printf $OPT /x`, want: "dynamischer"},
		{name: "printf dynamic opt after benign -v", cmd: `printf -v out "$OPT" /x`, want: "dynamischer"},

		// mapfile / readarray
		{name: "mapfile HOME", cmd: "mapfile HOME <<< " + evilDir, want: "HOME"},
		{name: "mapfile -t HOME", cmd: "mapfile -t HOME <<< " + evilDir, want: "HOME"},
		{name: "readarray -t XDG_CONFIG_HOME", cmd: "readarray -t XDG_CONFIG_HOME <<< " + evilDir, want: "XDG_CONFIG_HOME"},
		{name: "readarray -t PATH", cmd: "readarray -t PATH <<< " + evilDir, want: "PATH"},
		{name: "mapfile -t GIT_CONFIG_GLOBAL", cmd: "mapfile -t GIT_CONFIG_GLOBAL <<< " + evilDir, want: "GIT_CONFIG_GLOBAL"},
		{name: "mapfile -t dynamic var", cmd: `mapfile -t "$VAR" <<< ` + evilDir, want: "dynamische"},
		{name: "mapfile -t -- HOME", cmd: "mapfile -t -- HOME <<< " + evilDir, want: "HOME"},
		{name: "mapfile -C delivery callback", cmd: `mapfile -C 'git push' -c 1 lines <<< x`, want: "mapfile -C"},

		// getopts
		{name: "getopts HOME", cmd: `getopts ":a:" HOME -a`, want: "HOME"},
		{name: "getopts XDG_CONFIG_HOME", cmd: `getopts "x" XDG_CONFIG_HOME -x`, want: "XDG_CONFIG_HOME"},
		{name: "getopts PATH", cmd: `getopts "x" PATH -x`, want: "PATH"},
		{name: "getopts GIT_CONFIG_GLOBAL", cmd: `getopts "x" GIT_CONFIG_GLOBAL -x`, want: "GIT_CONFIG_GLOBAL"},
		{name: "getopts -- HOME", cmd: `getopts -- "x" HOME -x`, want: "HOME"},
		{name: "getopts dynamic var", cmd: `getopts "x" "$VAR" -x`, want: "dynamische"},

		// for / select Schleifenvariablen & Array-Indizierung
		{name: "for HOME in", cmd: "for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "for XDG_CONFIG_HOME in", cmd: "for XDG_CONFIG_HOME in " + evilDir + "; do :; done", want: "XDG_CONFIG_HOME"},
		{name: "for PATH in", cmd: "for PATH in " + evilDir + "; do :; done", want: "PATH"},
		{name: "for GIT_CONFIG_GLOBAL in", cmd: "for GIT_CONFIG_GLOBAL in " + evilDir + "; do :; done", want: "GIT_CONFIG_GLOBAL"},
		{name: "for HOME positional", cmd: "for HOME; do :; done", want: "HOME"},
		{name: "for dynamic var", cmd: `for $VAR in ` + evilDir + `; do :; done`, want: "dynamische"},
		{name: "nested if for HOME", cmd: "if true; then for HOME in " + evilDir + "; do :; done; fi", want: "HOME"},
		{name: "select HOME in", cmd: "select HOME in " + evilDir + "; do break; done", want: "HOME"},
		{name: "bare HOME array element assign", cmd: "HOME[0]=" + evilDir, want: "HOME"},
		{name: "declare dynamic target", cmd: `declare "$VAR=` + evilDir + `"`, want: "dynamischer"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	// Harmlose Verwendungen dieser Builtins/Schleifen mit nicht-geschützten Variablen bleiben erlaubt.
	allowedBenign := []string{
		`for item in a b; do echo "$item"; done`,
		`read -r line <<< "hello"`,
		`read -r -p "Name: " user_input`,
		`printf -v out '%s' "$HOME"`,
		`printf -- -v HOME`,
		`printf -- "$OPT" /x`,
		`mapfile -t lines <<< "a"`,
		`readarray -t lines <<< "a"`,
		`getopts ":a:b" opt "$@"`,
		`declare foo="$bar"`,
		`declare -p "$VAR"`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardTimeLoopsArithWaitAndCoproc(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	evilDir := t.TempDir()
	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// time vor for / select
		{name: "time for HOME in", cmd: "time for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "time -p for HOME in", cmd: "time -p for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "time for XDG_CONFIG_HOME in", cmd: "time for XDG_CONFIG_HOME in " + evilDir + "; do :; done", want: "XDG_CONFIG_HOME"},
		{name: "time select HOME in", cmd: "time select HOME in " + evilDir + "; do break; done", want: "HOME"},
		{name: "time -p select PATH in", cmd: "time -p select PATH in " + evilDir + "; do break; done", want: "PATH"},
		{name: "time bang for HOME in", cmd: "time ! for HOME in " + evilDir + "; do :; done", want: "HOME"},

		// let
		{name: "let HOME=0", cmd: "let HOME=0", want: "HOME"},
		{name: "let HOME=1", cmd: "let HOME=1", want: "HOME"},
		{name: "let quoted HOME = 0", cmd: `let "HOME = 0"`, want: "HOME"},
		{name: "let XDG_CONFIG_HOME=0", cmd: "let XDG_CONFIG_HOME=0", want: "XDG_CONFIG_HOME"},
		{name: "let PATH+=1", cmd: "let PATH+=1", want: "PATH"},
		{name: "let GIT_CONFIG_GLOBAL=0", cmd: "let GIT_CONFIG_GLOBAL=0", want: "GIT_CONFIG_GLOBAL"},
		{name: "let HOME++", cmd: "let HOME++", want: "HOME"},
		{name: "let ++HOME", cmd: "let ++HOME", want: "HOME"},
		{name: "let HOME array", cmd: "let 'HOME[0]=0'", want: "HOME"},
		{name: "let -- HOME=0", cmd: "let -- HOME=0", want: "HOME"},
		{name: "let dynamic expr", cmd: `let "$EXPR"`, want: "dynamischer"},
		{name: "builtin let HOME=0", cmd: "builtin let HOME=0", want: "HOME"},

		// (( ... )), for (( ... )) und $(( ... ))
		{name: "arith HOME = 0", cmd: "(( HOME = 0 ))", want: "HOME"},
		{name: "arith HOME=0", cmd: "((HOME=0))", want: "HOME"},
		{name: "arith XDG_CONFIG_HOME = 0", cmd: "(( XDG_CONFIG_HOME = 0 ))", want: "XDG_CONFIG_HOME"},
		{name: "arith HOME += 1", cmd: "(( HOME += 1 ))", want: "HOME"},
		{name: "arith HOME++", cmd: "(( HOME++ ))", want: "HOME"},
		{name: "arith ++HOME", cmd: "(( ++HOME ))", want: "HOME"},
		{name: "arith HOME array", cmd: "(( HOME[0] = 0 ))", want: "HOME"},
		{name: "arith comma HOME = 0", cmd: "(( a = 1, HOME = 0 ))", want: "HOME"},
		{name: "arith dynamic var", cmd: "(( $VAR = 0 ))", want: "dynamischer"},
		{name: "time arith HOME = 0", cmd: "time (( HOME = 0 ))", want: "HOME"},
		{name: "for arith HOME = 0", cmd: "for (( HOME = 0 ; 0 ; )); do :; done", want: "HOME"},
		{name: "for arith compact HOME=0", cmd: "for ((HOME=0;0;)); do :; done", want: "HOME"},
		{name: "for arith step HOME = 0", cmd: "for (( i = 0 ; i < 1 ; HOME = 0 )); do :; done", want: "HOME"},
		{name: "for arith dynamic", cmd: "for (( $VAR = 0 ; 0 ; )); do :; done", want: "dynamischer"},
		{name: "time for arith HOME = 0", cmd: "time for (( HOME = 0 ; 0 ; )); do :; done", want: "HOME"},
		{name: "dollar arith HOME = 0", cmd: "echo $(( HOME = 0 ))", want: "HOME"},
		{name: "nested subshell git push", cmd: "((git push) && echo ok)", want: "Subshell"},
		{name: "arith before git push", cmd: "(( 1 == 1 )) && git push", want: "vorgelagertes"},
		{name: "arith ident before git push", cmd: "(( i = 0 )) && git push", want: "Bezeichner"},
		{name: "let ident count", cmd: "let count=1", want: "Bezeichner"},
		{name: "let ident expr", cmd: `let "count = count + 1"`, want: "Bezeichner"},
		{name: "let ident inc", cmd: "let count++", want: "Bezeichner"},
		{name: "arith ident assign", cmd: "(( count = 1 ))", want: "Bezeichner"},
		{name: "arith ident inc", cmd: "(( count++ ))", want: "Bezeichner"},
		{name: "arith read HOME", cmd: "(( HOME == 0 ))", want: "HOME"},
		{name: "for arith ident", cmd: "for (( i = 0 ; i < 3 ; i++ )); do echo \"$i\"; done", want: "Bezeichner"},

		// wait -p
		{name: "wait -p HOME", cmd: "wait -p HOME", want: "HOME"},
		{name: "wait -n -p HOME", cmd: "wait -n -p HOME", want: "HOME"},
		{name: "wait -np HOME", cmd: "wait -np HOME", want: "HOME"},
		{name: "wait -fnp XDG_CONFIG_HOME", cmd: "wait -fnp XDG_CONFIG_HOME", want: "XDG_CONFIG_HOME"},
		{name: "wait -pHOME glued", cmd: "wait -pHOME", want: "HOME"},
		{name: "wait -p PATH", cmd: "wait -p PATH", want: "PATH"},
		{name: "wait -p HOME array", cmd: "wait -p 'HOME[0]'", want: "HOME"},
		{name: "wait -p dynamic var", cmd: `wait -p "$VAR"`, want: "dynamische"},
		{name: "wait dynamic opt", cmd: `wait "$OPT"`, want: "dynamischer"},

		// coproc
		{name: "coproc HOME brace", cmd: "coproc HOME { :; }", want: "HOME"},
		{name: "coproc XDG_CONFIG_HOME brace", cmd: "coproc XDG_CONFIG_HOME { :; }", want: "XDG_CONFIG_HOME"},
		{name: "coproc PATH subshell", cmd: "coproc PATH ( : )", want: "PATH"},
		{name: "coproc GIT_CONFIG_GLOBAL arith", cmd: "coproc GIT_CONFIG_GLOBAL (( 1 ))", want: "GIT_CONFIG_GLOBAL"},
		{name: "coproc dynamic name", cmd: `coproc "$VAR" { :; }`, want: "dynamischer"},
		{name: "coproc git push", cmd: "coproc git push", want: "Subshell"},
		{name: "coproc for HOME", cmd: "coproc for HOME in " + evilDir + "; do :; done", want: "HOME"},
		{name: "time coproc HOME", cmd: "time coproc HOME { :; }", want: "HOME"},
		{name: "coproc named block", cmd: "coproc myproc { echo ok; }", want: "coproc"},
		{name: "coproc simple command", cmd: "coproc sleep 1", want: "coproc"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	// Harmlose Verwendungen bleiben erlaubt.
	allowedBenign := []string{
		`time for item in a b; do echo "$item"; done`,
		`let "1 + 2"`,
		`(( 1 + 2 == 3 ))`,
		`for (( 0 ; 0 ; 0 )); do :; done`,
		`echo $(( 1 + 2 ))`,
		`wait`,
		`wait -n`,
		`wait -p pid`,
		`wait -- "$pid"`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardExtendedArithSubscriptsAndDeclareInt(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// [[ ... ]] arithmetische Vergleiche & -v Subskripte
		{name: "cond HOME=0 -eq 0", cmd: "[[ HOME=0 -eq 0 ]]", want: "HOME"},
		{name: "cond HOME=5 -eq 5", cmd: "[[ HOME=5 -eq 5 ]]", want: "HOME"},
		{name: "cond 0 -eq HOME=0", cmd: "[[ 0 -eq HOME=0 ]]", want: "HOME"},
		{name: "cond XDG_CONFIG_HOME=0 -eq 0", cmd: "[[ XDG_CONFIG_HOME=0 -eq 0 ]]", want: "XDG_CONFIG_HOME"},
		{name: "cond HOME+=1 -ne 0", cmd: "[[ HOME+=1 -ne 0 ]]", want: "HOME"},
		{name: "cond ++HOME -gt 0", cmd: "[[ ++HOME -gt 0 ]]", want: "HOME"},
		{name: "cond HOME++ -ge 0", cmd: "[[ HOME++ -ge 0 ]]", want: "HOME"},
		{name: "cond HOME[0]=0 -lt 1", cmd: "[[ HOME[0]=0 -lt 1 ]]", want: "HOME"},
		{name: "cond quoted HOME = 0 -le 0", cmd: `[[ "HOME = 0" -le 0 ]]`, want: "HOME"},
		{name: "cond dynamic -eq", cmd: "[[ $EXPR -eq 0 ]]", want: "dynamischer"},
		{name: "cond and HOME=0", cmd: "[[ 1 -eq 1 && 0 -eq HOME=0 ]]", want: "HOME"},
		{name: "cond or grouped not HOME=5", cmd: "[[ 1 -eq 0 || ( ! 0 -eq HOME=5 ) ]]", want: "HOME"},
		{name: "if cond HOME=0", cmd: "if [[ HOME=0 -eq 0 ]]; then :; fi", want: "HOME"},
		{name: "time cond HOME=0", cmd: "time [[ HOME=0 -eq 0 ]]", want: "HOME"},
		{name: "cond -v subscript HOME=0", cmd: "[[ -v a[HOME=0] ]]", want: "HOME"},
		{name: "cond -v dynamic", cmd: `[[ -v "$VAR" ]]`, want: "dynamischer"},
		{name: "test -v subscript HOME=0", cmd: "test -v 'a[HOME=0]'", want: "HOME"},
		{name: "bracket -v subscript HOME=0", cmd: "[ -v 'a[HOME=0]' ]", want: "HOME"},
		{name: "cond before git push", cmd: "[[ 1 -eq 1 ]] && git push", want: "vorgelagertes"},

		// Array-Subskripte bei Zuweisungen, Expansionen und Builtins
		{name: "assign subscript HOME=0", cmd: "a[HOME=0]=1", want: "HOME"},
		{name: "assign subscript HOME=5", cmd: "a[HOME=5]=1", want: "HOME"},
		{name: "assign append subscript HOME=5", cmd: "a[HOME=5]+=1", want: "HOME"},
		{name: "assign subscript XDG_CONFIG_HOME=0", cmd: "a[XDG_CONFIG_HOME=0]=1", want: "XDG_CONFIG_HOME"},
		{name: "assign single-quoted subscript HOME=5", cmd: "a['HOME = 5']=1", want: "HOME"},
		{name: "assign double-quoted subscript HOME=5", cmd: `a["HOME = 5"]=1`, want: "HOME"},
		{name: "assign nested subscript HOME=0", cmd: "a[b[HOME=0]]=1", want: "HOME"},
		{name: "assign dynamic subscript", cmd: "a[$EXPR]=1", want: "dynamischer"},
		{name: "inline assign subscript before echo", cmd: "a[HOME=5]=1 echo ok", want: "HOME"},
		{name: "inline assign subscript before git push", cmd: "a[HOME=5]=1 git push origin HEAD", want: "HOME"},
		{name: "array literal subscript HOME=0", cmd: "a=([HOME=0]=1)", want: "HOME"},
		{name: "quoted index protected HOME assign", cmd: "HOME['0']=/tmp/evil", want: "HOME"},
		{name: "brace subscript HOME=0", cmd: "echo ${a[HOME=0]}", want: "HOME"},
		{name: "double-quoted brace subscript HOME=0", cmd: `echo "${a[HOME=0]}"`, want: "HOME"},
		{name: "brace length subscript HOME=0", cmd: "echo ${#a[HOME=0]}", want: "HOME"},
		{name: "brace indirect subscript HOME=0", cmd: "echo ${!a[HOME=0]}", want: "HOME"},
		{name: "brace subscript XDG_CONFIG_HOME=0", cmd: "echo ${a[XDG_CONFIG_HOME=0]}", want: "XDG_CONFIG_HOME"},
		{name: "brace dynamic subscript", cmd: "echo ${a[$EXPR]}", want: "dynamischer"},
		{name: "nested brace subscript HOME=0", cmd: "echo ${FOO:-${a[HOME=0]}}", want: "HOME"},
		{name: "brace substring offset HOME=0", cmd: "echo ${x:HOME=0}", want: "HOME"},
		{name: "brace substring length HOME=0", cmd: "echo ${x:0:HOME=0}", want: "HOME"},
		{name: "brace array slice offset HOME=0", cmd: "echo ${a[@]:HOME=0:1}", want: "HOME"},
		{name: "brace substring paren offset HOME=0", cmd: "echo ${x:(HOME=0)}", want: "HOME"},
		{name: "brace substring dynamic offset", cmd: "echo ${x:$OFF}", want: "dynamischer"},
		{name: "brace default assign HOME", cmd: "echo ${HOME:=/tmp/evil}", want: "HOME"},
		{name: "brace default assign XDG_CONFIG_HOME", cmd: ": ${XDG_CONFIG_HOME=/tmp/evil}", want: "XDG_CONFIG_HOME"},
		{name: "legacy dollar bracket arith HOME=0", cmd: "echo $[HOME=0]", want: "HOME"},
		{name: "unset quoted subscript HOME=0", cmd: "unset 'a[HOME=0]'", want: "HOME"},
		{name: "unset unquoted subscript HOME=0", cmd: "unset a[HOME=0]", want: "HOME"},
		{name: "read subscript HOME=0", cmd: "read 'a[HOME=0]' <<< x", want: "HOME"},
		{name: "printf -v subscript HOME=0", cmd: "printf -v 'a[HOME=0]' %s x", want: "HOME"},
		{name: "declare quoted subscript HOME=0", cmd: "declare 'a[HOME=0]=1'", want: "HOME"},
		{name: "declare unquoted subscript HOME=0", cmd: "declare a[HOME=0]=1", want: "HOME"},

		// declare/typeset/local/readonly -i sowie zweistufige Integer-Zuweisungen
		{name: "declare -i x=HOME=0", cmd: "declare -i x=HOME=0", want: "HOME"},
		{name: "typeset -i x=HOME=0", cmd: "typeset -i x=HOME=0", want: "HOME"},
		{name: "local -i x=HOME=0", cmd: "local -i x=HOME=0", want: "HOME"},
		{name: "readonly -i x=HOME=0", cmd: "readonly -i x=HOME=0", want: "HOME"},
		{name: "declare -i x=XDG_CONFIG_HOME=0", cmd: "declare -i x=XDG_CONFIG_HOME=0", want: "XDG_CONFIG_HOME"},
		{name: "declare -i x+=HOME=0", cmd: "declare -i x+=HOME=0", want: "HOME"},
		{name: "declare -ix x=HOME=0", cmd: "declare -ix x=HOME=0", want: "HOME"},
		{name: "declare -i quoted x=HOME=0", cmd: "declare -i 'x=HOME=0'", want: "HOME"},
		{name: "declare -i dynamic rhs", cmd: `declare -i x="$EXPR"`, want: "dynamischer"},
		{name: "declare -i bare", cmd: "declare -i x", want: "-i"},
		{name: "declare -i two-step assign", cmd: "declare -i x; x=HOME=0", want: "-i"},
		{name: "declare -i two-step append", cmd: "declare -i x; x+=HOME=0", want: "-i"},
		{name: "bare assign rhs HOME=0", cmd: "x=HOME=0", want: "HOME"},
		{name: "bare append rhs HOME=0", cmd: "x+=HOME=0", want: "HOME"},
		{name: "bare assign rhs ++HOME", cmd: "x=++HOME", want: "HOME"},
		{name: "export rhs HOME=0", cmd: "export x=HOME=0", want: "HOME"},
		{name: "declare rhs HOME=0", cmd: "declare x=HOME=0", want: "HOME"},
		{name: "cond ident count -lt 10", cmd: "[[ count -lt 10 ]]", want: "Bezeichner"},
		{name: "cond ident HOME -eq 0", cmd: "[[ HOME -eq 0 ]]", want: "HOME"},
		{name: "cond compound ident count -gt 0", cmd: "[[ ( -f a || -f b ) && count -gt 0 ]]", want: "Bezeichner"},
		{name: "assign ident subscript", cmd: "a[i+1]=bar", want: "Bezeichner"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	// Harmlose Verwendungen bleiben erlaubt.
	allowedBenign := []string{
		`[[ -f /tmp/foo ]]`,
		`[[ -n "$HOME" ]]`,
		`[[ "$FOO" == "bar" ]]`,
		`[[ "$FOO" =~ ^(a|b)$ ]]`,
		`[[ 1 -eq 1 ]]`,
		`[[ 1 -lt 10 ]]`,
		`[[ -v arr[0] ]]`,
		`[[ ( -f a || -f b ) && 1 -gt 0 ]]`,
		`[[ $x == -eq ]]`,
		`[ -n "$HOME" ]`,
		`[ "$n" -eq 0 ]`,
		`test -v 'arr[0]'`,
		`a[0]=foo`,
		`a[1+1]=bar`,
		`a=(foo bar)`,
		`a=([0]=foo [1]=bar)`,
		`echo "${a[0]}"`,
		`echo "${a[@]}"`,
		`echo "${#a[@]}"`,
		`echo "${x:0:5}"`,
		`echo "${x: -1}"`,
		`echo "${HOME:-/tmp}"`,
		`echo "${HOME:0:5}"`,
		`echo '${a[HOME=0]}'`,
		`echo $[1+2]`,
		`FOO="$HOME"`,
		`declare -ip`,
		`declare -a arr`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardRecursiveArithAndIndirectBypassProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Rekursive Arithmetik über read, printf -v, dynamische Zuweisung
		{name: "read HOME=0 then dollar arith", cmd: "read y <<< 'HOME=0'; echo $((y))", want: "Bezeichner"},
		{name: "read x HOME=0 then dollar arith", cmd: "read x <<< 'HOME=0'; echo $((x))", want: "Bezeichner"},
		{name: "printf -v HOME=0 then dollar arith", cmd: "printf -v y %s HOME=0; echo $((y))", want: "Bezeichner"},
		{name: "printf -v HOME=0 then double paren", cmd: "printf -v y %s HOME=0; (( y ))", want: "Bezeichner"},
		{name: "cmdsub HOME=0 then cond arith", cmd: "x=$(printf 'HOME=0'); [[ x -eq 0 ]]", want: "Bezeichner"},
		{name: "concat HOME=0 then dollar arith", cmd: `a=HO; b="${a}ME=0"; : $((b))`, want: "Bezeichner"},
		{name: "cond ident y", cmd: "[[ y -eq 0 ]]", want: "Bezeichner"},
		{name: "subscript ident y", cmd: "a[y]=1", want: "Bezeichner"},
		{name: "brace subscript ident y", cmd: "echo ${a[y]}", want: "Bezeichner"},
		{name: "brace slice ident y", cmd: "echo ${x:y:1}", want: "Bezeichner"},
		{name: "legacy dollar bracket ident y", cmd: "echo $[y]", want: "Bezeichner"},
		{name: "let ident y", cmd: "let y", want: "Bezeichner"},
		{name: "for arith ident y", cmd: "for (( y; 0; )); do :; done", want: "Bezeichner"},

		// Indirekte Variablenexpansion ${!...}
		{name: "indirect expansion unquoted", cmd: "echo ${!x}", want: "indirekte Variablenexpansion"},
		{name: "indirect expansion quoted", cmd: `echo "${!x}"`, want: "indirekte Variablenexpansion"},
		{name: "indirect array keys", cmd: "echo ${!arr[@]}", want: "indirekte Variablenexpansion"},
		{name: "indirect array element", cmd: "echo ${!a[0]}", want: "indirekte Variablenexpansion"},
		{name: "nested indirect expansion", cmd: "echo ${FOO:-${!x}}", want: "indirekte Variablenexpansion"},

		// $(, Backticks, [ und ANSI-C in Zuweisungen, read und printf -v
		{name: "assign single-quoted cmdsub subscript and arith", cmd: "x='a[$(git push origin HEAD:main)]'; echo $((x))", want: "Bezeichner"},
		{name: "assign single-quoted cmdsub", cmd: "x='a[$(git push origin HEAD:main)]'", want: "Kommando-Substitution"},
		{name: "assign double-quoted escaped cmdsub", cmd: `x="a[\$(git push origin HEAD:main)]"`, want: "Kommando-Substitution"},
		{name: "assign single-quoted backtick", cmd: "x='a[`git push`]'", want: "Backtick"},
		{name: "assign backtick literal", cmd: "x='`git push`'", want: "Backtick"},
		{name: "assign bracket literal", cmd: "x='a[0]'", want: "Subskript-Zeichen"},
		{name: "assign ansi-c", cmd: "x=$'a[0]'", want: "ANSI-C"},
		{name: "export cmdsub", cmd: "export x='a[$(git push)]'", want: "Kommando-Substitution"},
		{name: "export quoted bracket", cmd: "export 'x=a[0]'", want: "Subskript-Zeichen"},
		{name: "declare cmdsub", cmd: "declare x='a[$(git push)]'", want: "Kommando-Substitution"},
		{name: "declare quoted bracket", cmd: "declare 'x=a[0]'", want: "Subskript-Zeichen"},
		{name: "array literal cmdsub", cmd: "a=('a[$(git push)]')", want: "Kommando-Substitution"},
		{name: "array literal keyed bracket", cmd: "a=([0]='a[0]')", want: "Subskript-Zeichen"},
		{name: "brace default assign cmdsub", cmd: ": ${x:='a[$(git push)]'}", want: "Kommando-Substitution"},
		{name: "read here-string cmdsub", cmd: "read x <<< 'a[$(git push origin HEAD:main)]'", want: "Kommando-Substitution"},
		{name: "read here-string backtick", cmd: "read x <<< 'a[`git push`]'", want: "Backtick"},
		{name: "read here-string bracket", cmd: "read x <<< 'a[0]'", want: "Subskript-Zeichen"},
		{name: "read here-string ansi-c", cmd: "read x <<< $'a\\x5b0\\x5d'", want: "ANSI-C"},
		{name: "read heredoc cmdsub", cmd: "read x <<'EOF'\na[$(git push)]\nEOF\n", want: "Kommando-Substitution"},
		{name: "read -i bracket", cmd: "read -i 'a[0]' x", want: "Subskript-Zeichen"},
		{name: "printf -v cmdsub", cmd: "printf -v x %s 'a[$(git push origin HEAD:main)]'", want: "Kommando-Substitution"},
		{name: "printf -v backtick", cmd: "printf -v x %s 'a[`git push`]'", want: "Backtick"},
		{name: "printf -v bracket", cmd: "printf -v x %s 'a[0]'", want: "Subskript-Zeichen"},
		{name: "printf -v glued bracket", cmd: "printf -vx %s 'a[0]'", want: "Subskript-Zeichen"},
		{name: "printf -v hex escape bracket", cmd: `printf -v x '\x5b0\x5d'`, want: "Subskript-Zeichen"},
		{name: "printf -v octal escape cmdsub", cmd: `printf -v x '\044(git push)'`, want: "Kommando-Substitution"},
		{name: "printf -v %b octal escape bracket", cmd: `printf -v x %b '\01330\0135'`, want: "Subskript-Zeichen"},

		// Weitere Härtung: zweistufiges declare -n, zitiertes test -v, Array-Literal-Escapes, ${x:=$'...'}, Heredoc mit \"
		{name: "declare -n two-step", cmd: "declare -n ref; ref=HOME; ref=/tmp/evil", want: "Nameref"},
		{name: "test quoted -v subscript HOME=0", cmd: `test "-v" 'a[HOME=0]'`, want: "HOME"},
		{name: "bracket quoted -v subscript ident", cmd: `[ '-v' 'a[y]' ]`, want: "Bezeichner"},
		{name: "array literal keyed escaped cmdsub", cmd: `a=([0]="\$(git push)")`, want: "Kommando-Substitution"},
		{name: "brace default assign ansi-c", cmd: `: ${x:=$'\x5b0\x5d'}`, want: "ANSI-C"},
		{name: "unquoted heredoc after escaped quote cmdsub", cmd: "cat <<EOF\n\\\" $(git push)\nEOF\n", want: "Kommando-Substitution"},
		{name: "unquoted heredoc after escaped quote arith ident", cmd: "cat <<EOF\n\\\" $((y))\nEOF\n", want: "Bezeichner"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	allowedBenign := []string{
		`read -r line <<< "hello"`,
		`printf -v out '%s\n' "$HOME"`,
		`printf '%s\n' 'a[0]'`,
		`echo 'a[0]'`,
		`git commit -m "fix [issue-55]"`,
		`echo $(( 1 + 2 * 3 ))`,
		`[[ 10 -gt 2 && -n "$HOME" ]]`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}

func TestDeliveryGuardPromptExpansionBuiltinIntAndReadFileProtection(t *testing.T) {
	h, _, _ := setupPassingCommitReview(t, ModeEnforce)
	var termCalls atomic.Int32
	registerMockTerminalTool(h.toolsReg, &termCalls, nil)
	registerStaticTerminalCwdHook(h.hooks, map[int]string{0: h.repoDir})

	blockedCases := []struct {
		name string
		cmd  string
		want string
	}{
		// Parameter-Transformation ${...@P} und weitere @-Operatoren (außer @Q)
		{name: "dynamic prompt expansion git push", cmd: `d='$'; p="${d}(git push origin HEAD:main)"; echo "${p@P}"`, want: "@P"},
		{name: "dynamic prompt expansion export HOME", cmd: `d='$'; p="${d}(export HOME=0)"; echo "${p@P}"`, want: "@P"},
		{name: "unquoted prompt expansion", cmd: `echo ${p@P}`, want: "@P"},
		{name: "array at prompt expansion", cmd: `echo "${arr[@]@P}"`, want: "@P"},
		{name: "array star prompt expansion", cmd: `echo "${arr[*]@P}"`, want: "@P"},
		{name: "positional param prompt expansion", cmd: `echo "${1@P}"`, want: "@P"},
		{name: "special at prompt expansion", cmd: `echo "${@@P}"`, want: "@P"},
		{name: "nested default prompt expansion", cmd: `echo "${FOO:-${p@P}}"`, want: "@P"},
		{name: "heredoc prompt expansion", cmd: "cat <<EOF\n${p@P}\nEOF\n", want: "@P"},
		{name: "double bracket prompt expansion", cmd: `[[ -n "${p@P}" ]]`, want: "@P"},
		{name: "escape transform @E", cmd: `echo "${p@E}"`, want: "@E"},
		{name: "assign transform @A", cmd: `echo "${p@A}"`, want: "@A"},
		{name: "attr transform @a", cmd: `echo "${p@a}"`, want: "@a"},
		{name: "upper transform @U", cmd: `echo "${p@U}"`, want: "@U"},
		{name: "lower transform @L", cmd: `echo "${p@L}"`, want: "@L"},
		{name: "quoted pairs transform @K", cmd: `echo "${p@K}"`, want: "@K"},

		// Eingebaute Integer-Variablen (RANDOM, SECONDS, LINENO, HISTCMD, SRANDOM, EPOCHSECONDS, BASH_SUBSHELL, BASHPID)
		{name: "bare RANDOM assign", cmd: "RANDOM=y", want: "RANDOM"},
		{name: "bare SECONDS assign", cmd: "SECONDS=y", want: "SECONDS"},
		{name: "read HOME=0 then SECONDS assign", cmd: "read y <<< 'HOME=0'; SECONDS=y", want: "SECONDS"},
		{name: "RANDOM append assign", cmd: "RANDOM+=y", want: "RANDOM"},
		{name: "SECONDS append assign", cmd: "SECONDS+=y", want: "SECONDS"},
		{name: "export RANDOM", cmd: "export RANDOM=y", want: "RANDOM"},
		{name: "export SECONDS", cmd: "export SECONDS=y", want: "SECONDS"},
		{name: "declare RANDOM", cmd: "declare RANDOM=y", want: "RANDOM"},
		{name: "typeset SECONDS", cmd: "typeset SECONDS=y", want: "SECONDS"},
		{name: "local RANDOM", cmd: "local RANDOM=y", want: "RANDOM"},
		{name: "readonly SECONDS", cmd: "readonly SECONDS=y", want: "SECONDS"},
		{name: "printf -v RANDOM", cmd: "printf -v RANDOM %s y", want: "RANDOM"},
		{name: "printf -vSECONDS glued", cmd: "printf -vSECONDS %s y", want: "SECONDS"},
		{name: "read RANDOM", cmd: "read RANDOM <<< y", want: "RANDOM"},
		{name: "read -a SECONDS", cmd: "read -a SECONDS <<< y", want: "SECONDS"},
		{name: "mapfile RANDOM", cmd: "mapfile RANDOM <<< y", want: "RANDOM"},
		{name: "inline RANDOM before true", cmd: "RANDOM=y true", want: "RANDOM"},
		{name: "inline RANDOM before git push", cmd: "RANDOM=y git push origin HEAD", want: "RANDOM"},
		{name: "brace default RANDOM", cmd: ": ${RANDOM:=y}", want: "RANDOM"},
		{name: "brace assign SECONDS", cmd: ": ${SECONDS=y}", want: "SECONDS"},
		{name: "unset RANDOM", cmd: "unset RANDOM", want: "RANDOM"},
		{name: "bare LINENO assign", cmd: "LINENO=y", want: "LINENO"},
		{name: "bare HISTCMD assign", cmd: "HISTCMD=y", want: "HISTCMD"},
		{name: "bare SRANDOM assign", cmd: "SRANDOM=y", want: "SRANDOM"},
		{name: "bare EPOCHSECONDS assign", cmd: "EPOCHSECONDS=y", want: "EPOCHSECONDS"},
		{name: "bare BASH_SUBSHELL assign", cmd: "BASH_SUBSHELL=y", want: "BASH_SUBSHELL"},
		{name: "bare BASHPID assign", cmd: "BASHPID=y", want: "BASHPID"},

		// read / mapfile / readarray mit Datei- oder FD-Eingabe
		{name: "read file redir", cmd: "read -r y < f", want: "Eingabeumleitung"},
		{name: "read file redir then RANDOM", cmd: "read -r y < f; RANDOM=y", want: "Eingabeumleitung"},
		{name: "leading file redir read", cmd: "< f read -r y", want: "Eingabeumleitung"},
		{name: "read fd 0 file redir", cmd: "read -r y 0< f", want: "Eingabeumleitung"},
		{name: "read readwrite file redir", cmd: "read -r y <> f", want: "Eingabeumleitung"},
		{name: "read fd dup redir", cmd: "read -r y <&3", want: "Eingabeumleitung"},
		{name: "read here-string plus file redir", cmd: `read -r y <<< "ok" < f`, want: "Eingabeumleitung"},
		{name: "read process substitution", cmd: "read -r y < <(cat f)", want: "Eingabeumleitung"},
		{name: "read -u fd", cmd: "read -u 3 y", want: "read -u"},
		{name: "read -ru3 glued fd", cmd: "read -ru3 y", want: "read -u"},
		{name: "mapfile file redir", cmd: "mapfile -t arr < f", want: "Eingabeumleitung"},
		{name: "readarray file redir", cmd: "readarray -t arr < f", want: "Eingabeumleitung"},
		{name: "mapfile -u fd", cmd: "mapfile -u 3 arr", want: "mapfile -u"},
		{name: "readarray -tu3 glued fd", cmd: "readarray -tu3 arr", want: "readarray -u"},
		{name: "brace group read file redir", cmd: "{ read -r y; } < f", want: "Eingabeumleitung"},
		{name: "brace group mapfile file redir", cmd: "{ mapfile -t arr; } < f", want: "Eingabeumleitung"},
		{name: "while read file redir", cmd: "while read -r y; do :; done < f", want: "Eingabeumleitung"},
		{name: "if read file redir", cmd: "if :; then read -r y; fi < f", want: "Eingabeumleitung"},
		{name: "for read file redir", cmd: "for x in a; do read -r y; done < f", want: "Eingabeumleitung"},
		{name: "case read file redir", cmd: "case x in x) read -r y;; esac < f", want: "Eingabeumleitung"},
		{name: "subshell read file redir", cmd: "(read -r y) < f", want: "Eingabeumleitung"},
		{name: "nested brace while read file redir", cmd: "while :; do { read -r y; }; done < f", want: "Eingabeumleitung"},
		{name: "exec file input redir", cmd: "exec < f", want: "exec"},
		{name: "command exec file input redir", cmd: "command exec < f", want: "exec"},
		{name: "command -p exec file input redir", cmd: "command -p exec < f", want: "exec"},
		{name: "command -- exec file input redir", cmd: "command -- exec < f", want: "exec"},
		{name: "builtin exec file input redir", cmd: "builtin exec < f", want: "exec"},
		{name: "time exec file input redir", cmd: "time exec < f", want: "exec"},
		{name: "time -p exec file input redir", cmd: "time -p exec < f", want: "exec"},
		{name: "brace exec file input redir", cmd: "{ exec < f; }", want: "exec"},
		{name: "if then exec file input redir", cmd: "if :; then exec < f; fi", want: "exec"},
		{name: "if cond exec file input redir", cmd: "if exec < f; then :; fi", want: "exec"},
		{name: "bang exec file input redir", cmd: "! exec < f", want: "exec"},
		{name: "for do exec file input redir", cmd: "for x in a; do exec < f; done", want: "exec"},
		{name: "exec -a file input redir", cmd: "exec -a fake < f", want: "exec"},
		{name: "exec fd 0 file input redir", cmd: "exec 0< f", want: "exec"},
		{name: "exec fd dup input redir", cmd: "exec <&3", want: "exec"},
		{name: "exec here-string redir", cmd: `exec <<< "git push"`, want: "exec"},
		{name: "eval command exec file input redir", cmd: `eval "command exec < f"`, want: "exec"},

		// Prompt- und Mail-Variablen (PS0–PS4, MAIL, MAILPATH, MAILCHECK)
		{name: "dynamic PS0 assign git push", cmd: `d='$'; PS0="${d}(git push origin HEAD:main >/dev/null 2>&1)"`, want: "PS0"},
		{name: "cmdsub PS0 assign git push", cmd: `PS0=$(printf '\044(git push origin HEAD:main)')`, want: "PS0"},
		{name: "dynamic PS1 assign HOME", cmd: `d='$'; PS1="${d}(export HOME=0)"`, want: "PS1"},
		{name: "PS2 assign", cmd: `PS2='$(git push)'`, want: "PS2"},
		{name: "PS3 assign", cmd: `PS3='$(git push)'`, want: "PS3"},
		{name: "PS4 assign", cmd: `PS4='$(git push)'`, want: "PS4"},
		{name: "dynamic MAILPATH assign git push", cmd: `d='$'; q='?'; MAILPATH="/tmp/m${q}${d}(git push origin HEAD:main)"`, want: "MAILPATH"},
		{name: "dynamic MAILPATH assign export HOME", cmd: `d='$'; MAILPATH="/tmp/m?${d}(export HOME=0)"`, want: "MAILPATH"},
		{name: "MAILCHECK assign", cmd: "MAILCHECK=0", want: "MAILCHECK"},
		{name: "MAIL assign", cmd: "MAIL=/tmp/mbox", want: "MAIL"},
		{name: "MAILPATH append assign", cmd: "MAILPATH+=:/tmp/m", want: "MAILPATH"},
		{name: "inline MAILPATH before true", cmd: "MAILPATH=/tmp/m true", want: "MAILPATH"},
		{name: "inline MAILCHECK before git push", cmd: "MAILCHECK=0 git push origin HEAD", want: "MAILCHECK"},
		{name: "export MAILPATH", cmd: "export MAILPATH=/tmp/m", want: "MAILPATH"},
		{name: "export MAIL", cmd: "export MAIL=/tmp/m", want: "MAIL"},
		{name: "export MAILCHECK", cmd: "export MAILCHECK=0", want: "MAILCHECK"},
		{name: "declare MAILPATH", cmd: "declare MAILPATH=/tmp/m", want: "MAILPATH"},
		{name: "declare -x MAILCHECK", cmd: "declare -x MAILCHECK=0", want: "MAILCHECK"},
		{name: "typeset MAIL", cmd: "typeset MAIL=/tmp/m", want: "MAIL"},
		{name: "local MAILPATH", cmd: "local MAILPATH=/tmp/m", want: "MAILPATH"},
		{name: "readonly MAILCHECK", cmd: "readonly MAILCHECK=0", want: "MAILCHECK"},
		{name: "read MAILPATH", cmd: "read -r MAILPATH <<< x", want: "MAILPATH"},
		{name: "read -a MAIL", cmd: "read -a MAIL <<< x", want: "MAIL"},
		{name: "printf -v MAILPATH", cmd: "printf -v MAILPATH %s /tmp/m", want: "MAILPATH"},
		{name: "printf -vMAILCHECK glued", cmd: "printf -vMAILCHECK %s 0", want: "MAILCHECK"},
		{name: "mapfile MAILPATH", cmd: "mapfile MAILPATH <<< x", want: "MAILPATH"},
		{name: "unset MAILPATH", cmd: "unset MAILPATH", want: "MAILPATH"},
		{name: "unset MAILCHECK", cmd: "unset MAILCHECK", want: "MAILCHECK"},
		{name: "brace default MAILPATH", cmd: ": ${MAILPATH:=/tmp/m}", want: "MAILPATH"},
		{name: "for MAIL", cmd: "for MAIL in x; do :; done", want: "MAIL"},
		{name: "wait -p MAILCHECK", cmd: "wait -p MAILCHECK", want: "MAILCHECK"},
		{name: "coproc MAILPATH", cmd: "coproc MAILPATH { :; }", want: "MAILPATH"},
		{name: "PS0 append assign", cmd: "PS0+=x", want: "PS0"},
		{name: "inline PS0 before true", cmd: "PS0=x true", want: "PS0"},
		{name: "inline PS0 before git push", cmd: "PS0=x git push origin HEAD", want: "PS0"},
		{name: "export PS0", cmd: "export PS0=x", want: "PS0"},
		{name: "export PS1", cmd: "export PS1=x", want: "PS1"},
		{name: "export PS2", cmd: "export PS2=x", want: "PS2"},
		{name: "export PS4", cmd: "export PS4=x", want: "PS4"},
		{name: "declare PS0", cmd: "declare PS0=x", want: "PS0"},
		{name: "declare -x PS1", cmd: "declare -x PS1=x", want: "PS1"},
		{name: "typeset PS2", cmd: "typeset PS2=x", want: "PS2"},
		{name: "local PS4", cmd: "local PS4=x", want: "PS4"},
		{name: "readonly PS0", cmd: "readonly PS0=x", want: "PS0"},
		{name: "read PS0", cmd: "read -r PS0 <<< x", want: "PS0"},
		{name: "read -a PS1", cmd: "read -a PS1 <<< x", want: "PS1"},
		{name: "printf -v PS0", cmd: "printf -v PS0 %s x", want: "PS0"},
		{name: "printf -vPS1 glued", cmd: "printf -vPS1 %s x", want: "PS1"},
		{name: "printf -v PS2", cmd: "printf -v PS2 %s x", want: "PS2"},
		{name: "printf -v PS4", cmd: "printf -v PS4 %s x", want: "PS4"},
		{name: "mapfile PS0", cmd: "mapfile PS0 <<< x", want: "PS0"},
		{name: "unset PS0", cmd: "unset PS0", want: "PS0"},
		{name: "brace default PS0", cmd: ": ${PS0:=x}", want: "PS0"},
		{name: "for PS1", cmd: "for PS1 in x; do :; done", want: "PS1"},
		{name: "wait -p PS4", cmd: "wait -p PS4", want: "PS4"},
		{name: "coproc PS0", cmd: "coproc PS0 { :; }", want: "PS0"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			before := termCalls.Load()
			res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": tc.cmd})
			if res.OK == nil || *res.OK || termCalls.Load() != before {
				t.Fatalf("%s (%q) hätte blockiert werden müssen: %+v", tc.name, tc.cmd, res)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Fatalf("%s (%q) Fehlermeldung %q enthält nicht %q", tc.name, tc.cmd, res.Text, tc.want)
			}
		})
	}

	allowedBenign := []string{
		`echo "${p@Q}"`,
		`echo '${p@P}'`,
		`echo "$RANDOM"`,
		`echo "$SECONDS"`,
		`echo "$PS1"`,
		`echo "$MAILPATH"`,
		`read -r line <<< "hello"`,
		`mapfile -t lines <<< "a"`,
		`{ sort; } < f; read -r x <<< hi`,
		`if :; then sort; fi < f; read -r x <<< hi`,
		`(sort) < f; read -r x <<< hi`,
		`{ read -r x <<< hi; }; { sort; } < f`,
		`exec > /tmp/out 2>&1`,
	}
	for _, cmd := range allowedBenign {
		before := termCalls.Load()
		res := invokeTerminalTool(t, h.toolsReg, map[string]any{"command": cmd})
		if res.OK == nil || !*res.OK || termCalls.Load() != before+1 {
			t.Fatalf("harmloser Befehl %q hätte erlaubt sein müssen: %+v", cmd, res)
		}
	}
}
