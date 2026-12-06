// Package archtest holds the repo's structural rules: mistakes that agents
// and humans have repeated in this codebase, made impossible to merge.
//
// The rules run as an ordinary Go test (`go test ./internal/archtest/`), so
// the same command runs locally, in `go test ./...`, and in CI. Every error
// names the replacement to use.
//
// An exception is a comment on the offending line (or the line above):
//
//	//archtest:allow <rule> reason="why" expires=YYYY-MM-DD approved-by=<human>
//
// A malformed or expired exception is itself a violation.
package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
	"time"
)

// Rule names, used in violations and in //archtest:allow comments.
const (
	RuleErrString      = "errstring"
	RuleUserIDLog      = "userid-log"
	RuleTestSeam       = "test-seam"
	RuleStateExpiry    = "state-expiry"
	RuleExternalCall   = "external-call"
	RuleIgnoredStorage = "ignored-storage-result"
)

// Violation is one broken rule at one source line.
type Violation struct {
	File string
	Line int
	Rule string
	Msg  string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s:%d: [%s] %s", v.File, v.Line, v.Rule, v.Msg)
}

// CheckSource parses one non-test Go file and returns every violation in it.
// path is the repo-relative slash path (it selects path-scoped rules).
func CheckSource(path string, src []byte, now time.Time) ([]Violation, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	c := &checker{fset: fset, file: f, path: path, now: now}
	c.indexExceptions()
	c.errString()
	c.userIDLog()
	c.testSeam()
	c.stateExpiry()
	c.externalCall()
	c.ignoredStorage()
	return c.out, nil
}

type exception struct {
	rule string
	ok   bool
}

type checker struct {
	fset *token.FileSet
	file *ast.File
	path string
	now  time.Time
	out  []Violation
	exc  map[int][]exception // line of the comment -> exceptions
}

var allowRe = regexp.MustCompile(`^//archtest:allow\s+(\S+)\s+(.*)$`)
var kvRe = regexp.MustCompile(`(\w[\w-]*)=("[^"]*"|\S+)`)

func (c *checker) indexExceptions() {
	c.exc = map[int][]exception{}
	for _, cg := range c.file.Comments {
		for _, cm := range cg.List {
			m := allowRe.FindStringSubmatch(cm.Text)
			if m == nil {
				continue
			}
			line := c.fset.Position(cm.Pos()).Line
			rule, rest := m[1], m[2]
			kv := map[string]string{}
			for _, p := range kvRe.FindAllStringSubmatch(rest, -1) {
				kv[p[1]] = strings.Trim(p[2], `"`)
			}
			ok := true
			switch {
			case strings.TrimSpace(kv["reason"]) == "" || strings.TrimSpace(kv["approved-by"]) == "":
				c.add(line, rule, `exception needs reason="..." and approved-by=<human>`)
				ok = false
			default:
				exp, err := time.Parse("2006-01-02", kv["expires"])
				if err != nil {
					c.add(line, rule, "exception needs expires=YYYY-MM-DD")
					ok = false
				} else if !c.now.Before(exp.AddDate(0, 0, 1)) {
					c.add(line, rule, fmt.Sprintf("exception expired on %s: fix the code or get a new approval", kv["expires"]))
					ok = false
				}
			}
			c.exc[line] = append(c.exc[line], exception{rule: rule, ok: ok})
		}
	}
}

func (c *checker) add(line int, rule, msg string) {
	c.out = append(c.out, Violation{File: c.path, Line: line, Rule: rule, Msg: msg})
}

// report records a violation unless a valid exception covers the line.
func (c *checker) report(pos token.Pos, rule, msg string) {
	line := c.fset.Position(pos).Line
	for _, l := range []int{line, line - 1} {
		for _, e := range c.exc[l] {
			if e.rule == rule {
				return // valid -> allowed; invalid -> already reported
			}
		}
	}
	c.add(line, rule, msg)
}

func selName(e ast.Expr) (pkg, name string, ok bool) {
	s, isSel := e.(*ast.SelectorExpr)
	if !isSel {
		return "", "", false
	}
	if id, isID := s.X.(*ast.Ident); isID {
		return id.Name, s.Sel.Name, true
	}
	return "", s.Sel.Name, true
}

func isPkgCall(n ast.Node, pkg string, names ...string) (*ast.CallExpr, bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	p, name, ok := selName(call.Fun)
	if !ok || p != pkg {
		return nil, false
	}
	for _, want := range names {
		if name == want {
			return call, true
		}
	}
	return nil, false
}

// errString: never branch on the text of an error.
func (c *checker) errString() {
	const msg = "do not match on the text of an error (strings.%s over err.Error()); " +
		"use errors.Is/errors.As with a typed or sentinel error from the owning package " +
		"(for ADK sessions see isSessionAlreadyExistsError in internal/agent)"
	for _, d := range c.file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		tainted := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
				for i, r := range as.Rhs {
					if id, ok := as.Lhs[i].(*ast.Ident); ok && c.usesErrText(r, tainted) {
						tainted[id.Name] = true
					}
				}
			}
			if call, ok := isPkgCall(n, "strings", "Contains", "ContainsAny", "HasPrefix", "HasSuffix", "Index", "EqualFold", "Count"); ok {
				for _, a := range call.Args {
					if c.usesErrText(a, tainted) {
						_, name, _ := selName(call.Fun)
						c.report(call.Pos(), RuleErrString, fmt.Sprintf(msg, name))
						break
					}
				}
			}
			return true
		})
	}
}

// usesErrText reports whether e contains a .Error() call or a variable derived from one.
func (c *checker) usesErrText(e ast.Expr, tainted map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if s, ok := x.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Error" && len(x.Args) == 0 {
				found = true
			}
		case *ast.Ident:
			if tainted[x.Name] {
				found = true
			}
		}
		return !found
	})
	return found
}

func isUserIDName(name string) bool {
	switch strings.ToLower(name) {
	case "userid", "uid":
		return true
	}
	return false
}

// isSessionIDExpr matches sessionID-ish names and sess.ID(): ADK session IDs
// embed the raw LINE user ID ("<userID>:<suffix>").
func isSessionIDExpr(n ast.Node) (string, bool) {
	switch x := n.(type) {
	case *ast.Ident:
		if strings.Contains(strings.ToLower(x.Name), "sessionid") {
			return x.Name, true
		}
	case *ast.SelectorExpr:
		if strings.Contains(strings.ToLower(x.Sel.Name), "sessionid") {
			return x.Sel.Name, true
		}
		if id, ok := x.X.(*ast.Ident); ok && x.Sel.Name == "ID" && strings.Contains(strings.ToLower(id.Name), "sess") {
			return id.Name + ".ID", true
		}
	}
	return "", false
}

// userIDLog: a LINE user ID is personal data; logs get redact.UserID(id).
func (c *checker) userIDLog() {
	ast.Inspect(c.file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		pkg, name, ok := selName(call.Fun)
		if !ok || pkg != "log" || name == "SetOutput" || name == "SetFlags" || name == "SetPrefix" || name == "New" {
			return true
		}
		for _, a := range call.Args {
			ast.Inspect(a, func(m ast.Node) bool {
				if _, ok := isPkgCall(m, "redact", "UserID", "SessionID"); ok {
					return false
				}
				if name, ok := isSessionIDExpr(m); ok {
					c.report(m.Pos(), RuleUserIDLog, fmt.Sprintf(
						"%s is logged raw; session IDs embed the LINE user ID: log redact.SessionID(%s) from internal/redact", name, name))
					return false
				}
				var hit string
				switch x := m.(type) {
				case *ast.Ident:
					if isUserIDName(x.Name) {
						hit = x.Name
					}
				case *ast.SelectorExpr:
					if isUserIDName(x.Sel.Name) {
						hit = x.Sel.Name
					}
				}
				if hit != "" {
					c.report(m.Pos(), RuleUserIDLog, fmt.Sprintf(
						"%s is logged raw; LINE user IDs are personal data: log redact.UserID(%s) from internal/redact", hit, hit))
					return false
				}
				return true
			})
		}
		return true
	})
}

var testSeamName = regexp.MustCompile(`ForTest|TestHook|Hook|^hook`)
var testSeamDoc = regexp.MustCompile(`(?i)(used|only|exists)\s+(in|for)\s+(the\s+)?test(s|ing)?\b|\btest[- ]only\b|\btesting only\b|\bfor testing\b`)

// testSeam: production code carries no hooks, setters or helpers that exist for tests.
func (c *checker) testSeam() {
	const msg = "%s looks like a test-only seam in production code; " +
		"inject a small interface (see qrObjectStore in internal/storage, CardStore, VisionClient) and fake it in a _test.go file"
	checkDoc := func(doc *ast.CommentGroup, pos token.Pos, name string) {
		if doc != nil && testSeamDoc.MatchString(doc.Text()) {
			c.report(pos, RuleTestSeam, fmt.Sprintf(msg, name+" (doc says it is for tests)"))
		}
	}
	ast.Inspect(c.file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			checkDoc(x.Doc, x.Pos(), x.Name.Name)
			if testSeamName.MatchString(x.Name.Name) {
				c.report(x.Pos(), RuleTestSeam, fmt.Sprintf(msg, x.Name.Name))
			}
		case *ast.Field:
			for _, nm := range x.Names {
				if testSeamName.MatchString(nm.Name) {
					c.report(nm.Pos(), RuleTestSeam, fmt.Sprintf(msg, nm.Name))
				}
				checkDoc(x.Doc, nm.Pos(), nm.Name)
			}
		case *ast.ValueSpec:
			for _, nm := range x.Names {
				if testSeamName.MatchString(nm.Name) {
					c.report(nm.Pos(), RuleTestSeam, fmt.Sprintf(msg, nm.Name))
				}
			}
		}
		return true
	})
}

func hasKey(lit *ast.CompositeLit, key string) bool {
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
				return true
			}
		}
	}
	return false
}

func litType(lit *ast.CompositeLit) (pkg, name string, ok bool) {
	return selName(lit.Type)
}

// stateExpiry: an interactive state without ExpiresAt never times out.
func (c *checker) stateExpiry() {
	ast.Inspect(c.file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || lit.Type == nil || len(lit.Elts) == 0 {
			return true
		}
		if p, name, ok := litType(lit); ok && p == "models" && name == "UserState" && !hasKey(lit, "ExpiresAt") {
			c.report(lit.Pos(), RuleStateExpiry,
				"models.UserState without ExpiresAt never expires; set ExpiresAt: <now> + config.InteractiveStateTimeoutSeconds "+
					"(or config.PendingBacksideTimeoutSeconds)")
		}
		return true
	})
}

// externalCall: every call that leaves the process is bounded and cancellable.
func (c *checker) externalCall() {
	inInternal := strings.HasPrefix(c.path, "internal/")
	ast.Inspect(c.file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "http" && x.Sel.Name == "DefaultClient" {
				c.report(x.Pos(), RuleExternalCall, "http.DefaultClient has no timeout; build an &http.Client{Timeout: ...} (see NewSDKLineMessenger in internal/bot)")
			}
		case *ast.CallExpr:
			if _, ok := isPkgCall(x, "http", "Get", "Post", "Head", "PostForm", "NewRequest"); ok {
				c.report(x.Pos(), RuleExternalCall, "package-level http helpers use no timeout/context; use http.NewRequestWithContext with a client that has Timeout set")
			}
			if _, ok := isPkgCall(x, "messaging_api", "NewMessagingApiAPI", "NewMessagingApiBlobAPI"); ok && len(x.Args) < 2 {
				c.report(x.Pos(), RuleExternalCall, "LINE SDK client built with the default http.Client (no timeout); pass messaging_api.WithHTTPClient / WithBlobHTTPClient with a Timeout")
			}
			if inInternal {
				if _, ok := isPkgCall(x, "context", "Background", "TODO"); ok {
					c.report(x.Pos(), RuleExternalCall, "internal/ code must derive its context from the caller's ctx so deadlines and SIGTERM cancel it; only cmd/ may create a root context")
				}
			}
		case *ast.CompositeLit:
			if x.Type == nil {
				return true
			}
			p, name, ok := litType(x)
			if !ok || p != "http" {
				return true
			}
			if name == "Client" && !hasKey(x, "Timeout") {
				c.report(x.Pos(), RuleExternalCall, "http.Client without Timeout can hang forever; set Timeout (see config.LineHTTPTimeoutSeconds)")
			}
			if name == "Server" && !hasKey(x, "ReadHeaderTimeout") {
				c.report(x.Pos(), RuleExternalCall, "http.Server without ReadHeaderTimeout is open to slowloris; set ReadHeaderTimeout")
			}
		}
		return true
	})
}

var storageMutations = map[string]bool{
	"AddNamecard": true, "UpdateNamecard": true, "UpdateNamecardMemo": true,
	"UpdateNamecardField": true, "RemoveRedundantData": true,
}

// ignoredStorage: these methods report failure through their return value; dropping it claims success.
func (c *checker) ignoredStorage() {
	const msg = "result of %s is dropped, so a failed write is reported as success; check it and reply config-level failure text 儲存失敗，請稍後再試 (see FinalizeAndSaveCard in internal/bot)"
	check := func(e ast.Expr) {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return
		}
		if _, name, ok := selName(call.Fun); ok && storageMutations[name] {
			c.report(call.Pos(), RuleIgnoredStorage, fmt.Sprintf(msg, name))
		}
	}
	ast.Inspect(c.file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ExprStmt:
			check(x.X)
		case *ast.AssignStmt:
			allBlank := true
			for _, l := range x.Lhs {
				if id, ok := l.(*ast.Ident); !ok || id.Name != "_" {
					allBlank = false
				}
			}
			if allBlank && len(x.Rhs) == 1 {
				check(x.Rhs[0])
			}
		}
		return true
	})
}
