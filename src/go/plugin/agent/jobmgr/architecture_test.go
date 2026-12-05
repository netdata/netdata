// SPDX-License-Identifier: GPL-3.0-or-later

package jobmgr_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pluginsImportRoot     = "github.com/netdata/netdata/go/plugins/"
	jobmgrImportPath      = pluginsImportRoot + "plugin/agent/jobmgr"
	lifecycleImportPath   = jobmgrImportPath + "/lifecycle"
	agentImportPath       = pluginsImportRoot + "plugin/agent"
	agentHostImportPath   = pluginsImportRoot + "cmd/internal/agenthost"
	compositionImportPath = jobmgrImportPath + "/composition"
)

type packageRule struct {
	neutral           bool
	mayImportSiblings bool
}

var activePackageRules = map[string]packageRule{
	"lifecycle":     {neutral: true},
	"containment":   {},
	"functions":     {},
	"joboutput":     {},
	"secrets":       {},
	"discovery":     {},
	"ownershipgate": {},
	"composition":   {mayImportSiblings: true},
}

func TestActivePackageLayering(t *testing.T) {
	root := jobmgrSourceRoot(t)
	for name, rule := range activePackageRules {
		t.Run(name, func(t *testing.T) {
			files, err := productionGoFiles(filepath.Join(root, name))
			require.NoError(t, err)
			require.NotEmpty(t, files)

			for _, path := range files {
				file := parseGoFile(t, path)
				for _, imported := range file.Imports {
					importPath, err := strconv.Unquote(imported.Path.Value)
					require.NoError(t, err)
					require.NotEqual(t, "C", importPath)
					checkActiveImport(t, rule, importPath)
				}
			}
		})
	}
}

// The ownership gate is control plane only: the per-cycle job runtime does
// not import the consumer or the gate. The check covers direct imports;
// ownershipunit, which the runtime uses for unit types, imports the
// consumer package itself.
func TestJobRuntimeDoesNotImportOwnership(t *testing.T) {
	files, err := productionGoFiles(filepath.Join(jobmgrSourceRoot(t), "..", "..", "framework", "jobruntime"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, path := range files {
		for _, imported := range parseGoFile(t, path).Imports {
			importPath, err := strconv.Unquote(imported.Path.Value)
			require.NoError(t, err)
			assert.NotEqual(t, pluginsImportRoot+"pkg/ownership", importPath, path)
			assert.NotEqual(t, jobmgrImportPath+"/ownershipgate", importPath, path)
		}
	}
}

func TestCommandKernelRoutesOperationActionsThroughOwnershipGate(t *testing.T) {
	root := jobmgrSourceRoot(t)
	files, err := productionGoFilesRecursive(root)
	require.NoError(t, err)

	directSenders := make(map[string]int)
	for _, path := range files {
		relativeDirectory, err := filepath.Rel(root, filepath.Dir(path))
		require.NoError(t, err)
		packageName := "jobmgr"
		if relativeDirectory != "." {
			packageName += "/" + filepath.ToSlash(relativeDirectory)
		}
		file := parseGoFile(t, path)
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if ok && selector.Sel.Name == "SendAction" {
					directSenders[packageName+"."+function.Name.Name]++
				}
				return true
			})
		}
	}

	// Operation, resource-shutdown and one-shot work each have one action owner.
	require.Equal(t, map[string]int{
		"jobmgr.completeOneShotTask": 1,
		"jobmgr.sendOperationAction": 1,
		"jobmgr.sendShutdownAction":  1,
	}, directSenders)
}

func TestProductionConstructionBoundaries(t *testing.T) {
	root := filepath.Clean(filepath.Join(jobmgrSourceRoot(t), "../../.."))
	roots := map[string]string{
		"godplugin":      "cmd/godplugin/main.go",
		"ibmdplugin":     "cmd/ibmdplugin/main.go",
		"scriptsdplugin": "cmd/scriptsdplugin/main.go",
	}
	for name, path := range roots {
		t.Run(name, func(t *testing.T) {
			files := []string{filepath.Join(root, path)}
			assertImportedCallCount(t, files, agentImportPath, "New", 1)
			assertImportedCallCount(t, files, agentHostImportPath, "Run", 1)
		})
	}

	files, err := productionGoFiles(filepath.Join(root, "plugin/agent"))
	require.NoError(t, err)
	assertImportedCallCount(t, files, compositionImportPath, "NewProcess", 1)

	files, err = productionGoFiles(filepath.Join(root, "plugin/agent/jobmgr/composition"))
	require.NoError(t, err)
	assertImportedCallCount(t, files, jobmgrImportPath, "NewCommandKernel", 1)
}

func assertImportedCallCount(t *testing.T, files []string, importPath, function string, want int) {
	t.Helper()
	count := 0
	for _, path := range files {
		file := parseGoFile(t, path)
		aliases := make(map[string]struct{})
		for _, imported := range file.Imports {
			path, err := strconv.Unquote(imported.Path.Value)
			require.NoError(t, err)
			if path != importPath {
				continue
			}
			alias := filepath.Base(path)
			if imported.Name != nil {
				alias = imported.Name.Name
			}
			if alias != "_" && alias != "." {
				aliases[alias] = struct{}{}
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != function {
				return true
			}
			identifier, ok := selector.X.(*ast.Ident)
			if !ok {
				return true
			}
			if _, ok := aliases[identifier.Name]; ok {
				count++
			}
			return true
		})
	}
	assert.Equal(t, want, count, "%s.%s", importPath, function)
}

func checkActiveImport(t *testing.T, rule packageRule, importPath string) {
	t.Helper()
	if rule.neutral {
		assert.False(t, strings.HasPrefix(importPath, pluginsImportRoot))
		return
	}
	if rule.mayImportSiblings || importPath == jobmgrImportPath || importPath == lifecycleImportPath {
		return
	}
	assert.False(t, strings.HasPrefix(importPath, jobmgrImportPath+"/"))
}

func productionGoFiles(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		files = append(files, filepath.Join(root, entry.Name()))
	}
	return files, nil
}

func productionGoFilesRecursive(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			relative = filepath.ToSlash(relative)
			if entry.Name() == "testdata" || relative == "internal/jobmgrtest" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".go") && !strings.HasSuffix(entry.Name(), "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}

func parseGoFile(t *testing.T, path string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	return file
}

func jobmgrSourceRoot(t *testing.T) string {
	t.Helper()
	root, err := os.Getwd()
	require.NoError(t, err)
	return root
}
