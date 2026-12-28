package internal_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const apiModulePath = "github.com/Keita-0025/patto/apps/api"

var businessModules = []string{
	"internal/matching",
	"internal/room",
	"internal/call",
	"internal/safety",
}

var registeredInternalPackages = map[string]bool{
	"internal/matching":          true,
	"internal/room":              true,
	"internal/call":              true,
	"internal/safety":            true,
	"internal/adapter/ddb":       true,
	"internal/adapter/turn":      true,
	"internal/adapter/apigw":     true,
	"internal/adapter/turnstile": true,
}

var forbiddenTimeSymbols = map[string]bool{
	"Now":   true,
	"Since": true,
	"Until": true,
}

type packageInfo struct {
	relPath   string
	fileCount int
	imports   []string
	timeRefs  []string
}

type archReport struct {
	checkedCounts map[string]int
	violations    []string
}

func inspectArchitecture(apiRoot string, modulePath string) (archReport, error) {
	internalRoot := filepath.Join(apiRoot, "internal")
	pkgs := make(map[string]*packageInfo)
	var guardViolations []string

	err := filepath.WalkDir(apiRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") {
			return nil
		}

		relFile, err := filepath.Rel(apiRoot, path)
		if err != nil {
			return err
		}
		relFile = filepath.ToSlash(relFile)

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}

		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//nolint") {
					guardViolations = append(guardViolations, fmt.Sprintf("forbidden nolint directive in %s", relFile))
				}
			}
		}

		if strings.HasSuffix(name, "_test.go") {
			ast.Inspect(file, func(n ast.Node) bool {
				callExpr, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := callExpr.Fun.(*ast.SelectorExpr)
				if ok && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow") {
					guardViolations = append(guardViolations, fmt.Sprintf("forbidden test skip (%s) in %s", sel.Sel.Name, relFile))
				}
				return true
			})
			return nil
		}

		if !strings.HasPrefix(path, internalRoot+string(filepath.Separator)) {
			return nil
		}

		dir := filepath.Dir(path)
		relDir, err := filepath.Rel(apiRoot, dir)
		if err != nil {
			return err
		}
		relDir = filepath.ToSlash(relDir)

		info, ok := pkgs[relDir]
		if !ok {
			info = &packageInfo{relPath: relDir}
			pkgs[relDir] = info
		}
		info.fileCount++

		timeAliases := map[string]bool{}
		dotTimeImport := false
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return fmt.Errorf("unquote import in %s: %w", path, err)
			}
			if !slices.Contains(info.imports, importPath) {
				info.imports = append(info.imports, importPath)
			}
			if importPath == "time" {
				switch {
				case imp.Name == nil:
					timeAliases["time"] = true
				case imp.Name.Name == ".":
					dotTimeImport = true
				case imp.Name.Name != "_":
					timeAliases[imp.Name.Name] = true
				}
			}
		}

		if len(timeAliases) > 0 || dotTimeImport {
			var visit func(n ast.Node)
			visit = func(n ast.Node) {
				if n == nil {
					return
				}
				switch node := n.(type) {
				case *ast.SelectorExpr:
					if ident, ok := node.X.(*ast.Ident); ok && ident.Obj == nil && timeAliases[ident.Name] && forbiddenTimeSymbols[node.Sel.Name] {
						info.timeRefs = append(info.timeRefs, fmt.Sprintf("%s (%s.%s)", filepath.Base(path), ident.Name, node.Sel.Name))
					}
					visit(node.X)
					return
				case *ast.KeyValueExpr:
					visit(node.Value)
					return
				case *ast.Field:
					visit(node.Type)
					return
				case *ast.Ident:
					if dotTimeImport && node.Obj == nil && forbiddenTimeSymbols[node.Name] {
						info.timeRefs = append(info.timeRefs, fmt.Sprintf("%s (%s)", filepath.Base(path), node.Name))
					}
					return
				}
				ast.Inspect(n, func(child ast.Node) bool {
					if child == n || child == nil {
						return true
					}
					visit(child)
					return false
				})
			}
			for _, decl := range file.Decls {
				visit(decl)
			}
		}

		return nil
	})
	if err != nil {
		return archReport{}, err
	}

	report := archReport{
		checkedCounts: make(map[string]int, len(businessModules)),
		violations:    guardViolations,
	}

	relPaths := make([]string, 0, len(pkgs))
	for rel := range pkgs {
		relPaths = append(relPaths, rel)
	}
	sort.Strings(relPaths)

	for _, rel := range relPaths {
		if !registeredInternalPackages[rel] {
			report.violations = append(report.violations, fmt.Sprintf("unregistered internal package: %s", rel))
		}
	}

	for _, mod := range businessModules {
		info, ok := pkgs[mod]
		if !ok || info.fileCount == 0 {
			report.checkedCounts[mod] = 0
			report.violations = append(report.violations, fmt.Sprintf("business module has 0 checked Go files: %s", mod))
			continue
		}
		report.checkedCounts[mod] = info.fileCount
		for _, ref := range info.timeRefs {
			report.violations = append(report.violations, fmt.Sprintf("forbidden time clock reference in %s/%s", mod, ref))
		}
	}

	report.violations = append(report.violations, detectCycles(pkgs, modulePath)...)

	for _, mod := range businessModules {
		if _, ok := pkgs[mod]; !ok {
			continue
		}
		report.violations = append(report.violations, checkForbiddenTransitiveImports(mod, pkgs, modulePath)...)
	}

	return report, nil
}

func detectCycles(pkgs map[string]*packageInfo, modulePath string) []string {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[string]int, len(pkgs))
	var violations []string
	var stack []string

	prefix := modulePath + "/"

	var dfs func(rel string)
	dfs = func(rel string) {
		state[rel] = visiting
		stack = append(stack, rel)

		info := pkgs[rel]
		if info != nil {
			for _, imp := range info.imports {
				if !strings.HasPrefix(imp, prefix) {
					continue
				}
				targetRel := strings.TrimPrefix(imp, prefix)
				if _, exists := pkgs[targetRel]; !exists {
					continue
				}
				switch state[targetRel] {
				case visiting:
					idx := slices.Index(stack, targetRel)
					cyclePath := append(append([]string(nil), stack[idx:]...), targetRel)
					violations = append(violations, fmt.Sprintf("cyclic dependency detected: %s", strings.Join(cyclePath, " -> ")))
				case unvisited:
					dfs(targetRel)
				}
			}
		}

		stack = stack[:len(stack)-1]
		state[rel] = visited
	}

	keys := make([]string, 0, len(pkgs))
	for k := range pkgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if state[k] == unvisited {
			dfs(k)
		}
	}

	return violations
}

func isForbiddenImport(imp string, modulePath string) bool {
	exactOrPrefix := []string{
		"github.com/aws",
		"net/http",
		"database/sql",
		"math/rand",
		"crypto/rand",
		modulePath + "/internal/adapter",
		modulePath + "/cmd",
	}
	for _, forbidden := range exactOrPrefix {
		if imp == forbidden || strings.HasPrefix(imp, forbidden+"/") {
			return true
		}
	}
	return false
}

func checkForbiddenTransitiveImports(startMod string, pkgs map[string]*packageInfo, modulePath string) []string {
	var violations []string
	seenPkg := map[string]bool{startMod: true}
	queue := []string{startMod}
	prefix := modulePath + "/"

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		info := pkgs[curr]
		if info == nil {
			continue
		}
		for _, imp := range info.imports {
			if isForbiddenImport(imp, modulePath) {
				violations = append(violations, fmt.Sprintf("forbidden import from %s (via %s): %s", startMod, curr, imp))
				continue
			}
			if strings.HasPrefix(imp, prefix) {
				nextRel := strings.TrimPrefix(imp, prefix)
				if !registeredInternalPackages[nextRel] {
					violations = append(violations, fmt.Sprintf("unregistered module import from %s (via %s): %s", startMod, curr, imp))
					continue
				}
				if !seenPkg[nextRel] {
					seenPkg[nextRel] = true
					queue = append(queue, nextRel)
				}
			}
		}
	}

	return violations
}

func TestBusinessModuleArchitecture(t *testing.T) {
	apiRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve api root: %v", err)
	}

	report, err := inspectArchitecture(apiRoot, apiModulePath)
	if err != nil {
		t.Fatalf("inspect architecture: %v", err)
	}

	for _, mod := range businessModules {
		if report.checkedCounts[mod] == 0 {
			t.Fatalf("expected non-zero checked files for %s", mod)
		}
	}
	if len(report.violations) > 0 {
		t.Fatalf("architecture violations:\n%s", strings.Join(report.violations, "\n"))
	}

	args := []string{"list", "-f", "{{.ImportPath}} {{join .Deps \" \"}}", "./internal/matching", "./internal/room", "./internal/call", "./internal/safety"}
	cmd := exec.Command("go", args...)
	cmd.Dir = apiRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list deps failed: %v\n%s", err, string(out))
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(businessModules) {
		t.Fatalf("expected %d business modules from go list, got %d", len(businessModules), len(lines))
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pkgPath := fields[0]
		for _, dep := range fields[1:] {
			if isForbiddenImport(dep, apiModulePath) {
				t.Fatalf("transitive forbidden dependency in %s: %s", pkgPath, dep)
			}
		}
	}
}

func writeFixtureTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	baseFiles := map[string]string{
		"internal/matching/matching.go": "package matching\n",
		"internal/room/room.go":         "package room\n",
		"internal/call/call.go":         "package call\n",
		"internal/safety/safety.go":     "package safety\n",
	}
	for rel, content := range files {
		if content == "" {
			delete(baseFiles, rel)
			continue
		}
		baseFiles[rel] = content
	}
	for rel, content := range baseFiles {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return root
}

func TestArchitectureGuardDetectsViolations(t *testing.T) {
	tests := []struct {
		name        string
		files       map[string]string
		wantContain string
	}{
		{
			name: "direct net/http import in business module",
			files: map[string]string{
				"internal/call/call.go": "package call\nimport _ \"net/http\"\n",
			},
			wantContain: "forbidden import from internal/call (via internal/call): net/http",
		},
		{
			name: "direct aws sdk import in business module",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport _ \"github.com/aws/aws-sdk-go-v2/service/dynamodb\"\n",
			},
			wantContain: "forbidden import from internal/matching (via internal/matching): github.com/aws/aws-sdk-go-v2/service/dynamodb",
		},
		{
			name: "direct math/rand/v2 import in business module",
			files: map[string]string{
				"internal/room/room.go": "package room\nimport _ \"math/rand/v2\"\n",
			},
			wantContain: "forbidden import from internal/room (via internal/room): math/rand/v2",
		},
		{
			name: "direct crypto/rand import in business module",
			files: map[string]string{
				"internal/safety/safety.go": "package safety\nimport _ \"crypto/rand\"\n",
			},
			wantContain: "forbidden import from internal/safety (via internal/safety): crypto/rand",
		},
		{
			name: "direct adapter import in business module",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport _ \"" + apiModulePath + "/internal/adapter/ddb\"\n",
			},
			wantContain: "forbidden import from internal/matching",
		},
		{
			name: "indirect forbidden import via another business module",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport _ \"" + apiModulePath + "/internal/room\"\n",
				"internal/room/room.go":         "package room\nimport _ \"database/sql\"\n",
			},
			wantContain: "forbidden import from internal/matching (via internal/room): database/sql",
		},
		{
			name: "cyclic dependency between internal packages",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport _ \"" + apiModulePath + "/internal/room\"\n",
				"internal/room/room.go":         "package room\nimport _ \"" + apiModulePath + "/internal/matching\"\n",
			},
			wantContain: "cyclic dependency detected:",
		},
		{
			name: "unregistered internal package fail-closed",
			files: map[string]string{
				"internal/shadow/shadow.go": "package shadow\n",
			},
			wantContain: "unregistered internal package: internal/shadow",
		},
		{
			name: "unregistered non-internal module package import fail-closed",
			files: map[string]string{
				"internal/call/call.go": "package call\nimport _ \"" + apiModulePath + "/pkg/clock\"\n",
			},
			wantContain: "unregistered module import from internal/call (via internal/call): " + apiModulePath + "/pkg/clock",
		},
		{
			name: "missing business module fails zero-count check",
			files: map[string]string{
				"internal/safety/safety.go": "",
			},
			wantContain: "business module has 0 checked Go files: internal/safety",
		},
		{
			name: "forbidden time.Now function value reference via aliased import",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport clk \"time\"\nvar f = clk.Now\n",
			},
			wantContain: "forbidden time clock reference in internal/matching/matching.go (clk.Now)",
		},
		{
			name: "forbidden time.Since call in business module",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport \"time\"\nfunc f(t time.Time) { _ = time.Since(t) }\n",
			},
			wantContain: "forbidden time clock reference in internal/matching/matching.go (time.Since)",
		},
		{
			name: "forbidden time.Until call in business module",
			files: map[string]string{
				"internal/matching/matching.go": "package matching\nimport \"time\"\nfunc f(t time.Time) { _ = time.Until(t) }\n",
			},
			wantContain: "forbidden time clock reference in internal/matching/matching.go (time.Until)",
		},
		{
			name: "forbidden nolint directive anywhere in api",
			files: map[string]string{
				"internal/call/call.go": "package call\n//nolint:gosec\nfunc f() {}\n",
			},
			wantContain: "forbidden nolint directive in internal/call/call.go",
		},
		{
			name: "forbidden t.Skip in test files",
			files: map[string]string{
				"internal/call/call_test.go": "package call\nimport \"testing\"\nfunc TestX(t *testing.T) { t.Skip(\"skip\") }\n",
			},
			wantContain: "forbidden test skip (Skip) in internal/call/call_test.go",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := writeFixtureTree(t, tc.files)
			report, err := inspectArchitecture(root, apiModulePath)
			if err != nil {
				t.Fatalf("inspect fixture: %v", err)
			}
			joined := strings.Join(report.violations, "\n")
			if !strings.Contains(joined, tc.wantContain) {
				t.Fatalf("expected violation containing %q, got:\n%s", tc.wantContain, joined)
			}
		})
	}
}

func TestArchitectureGuardAllowsShadowedTimeIdentifiers(t *testing.T) {
	root := writeFixtureTree(t, map[string]string{
		"internal/matching/matching.go": `package matching
import "time"
func f(d time.Duration) int {
	time := struct{ Now int }{Now: int(d)}
	return time.Now
}
`,
		"internal/room/room.go": `package room
import . "time"
func g(d Duration) int {
	Now := int(d)
	return Now
}
`,
	})
	report, err := inspectArchitecture(root, apiModulePath)
	if err != nil {
		t.Fatalf("inspect fixture: %v", err)
	}
	if len(report.violations) > 0 {
		t.Fatalf("expected no violations for shadowed identifiers, got:\n%s", strings.Join(report.violations, "\n"))
	}
}
