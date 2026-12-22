package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func execListTree(t *testing.T, tool *ListTreeTool, args string) (string, error) {
	t.Helper()
	return tool.Execute(context.Background(), json.RawMessage(args))
}

func TestListTreeTool_Name(t *testing.T) {
	tool := NewListTreeTool(t.TempDir())
	if tool.Name() != "list_tree" {
		t.Errorf("expected 'list_tree', got %q", tool.Name())
	}
	if def := tool.Definition(); def.Name != "list_tree" || def.InputSchema == nil || def.Description == "" {
		t.Errorf("definition incomplete: %+v", def)
	}
}

func TestListTreeTool_Execute(t *testing.T) {
	cases := []struct {
		name    string
		files   []string
		gitign  string
		args    string
		want    []string
		notWant []string
	}{
		{
			name:  "lists nested entries with trailing slash on directories",
			files: []string{"main.go", "sub/a.go", "sub/deep/b.go"},
			args:  `{}`,
			want:  []string{"main.go", "sub/", "  a.go", "  deep/", "    b.go"},
		},
		{
			name:  "max_depth limits recursion",
			files: []string{"sub/a.go", "sub/deep/b.go"},
			args:  `{"max_depth":1}`,
			want:  []string{"sub/"},
			// 深度 1 只列直接子项
			notWant: []string{"a.go", "deep/", "b.go"},
		},
		{
			name:    "gitignore filters files and whole directories",
			files:   []string{"keep.go", "skip.log", "build/out.bin", "build/nested/x.go", "keepdir/y.go"},
			gitign:  "*.log\nbuild/\n",
			args:    `{}`,
			want:    []string{"keep.go", "keepdir/", "  y.go"},
			notWant: []string{"skip.log", "build/", "out.bin", "nested/", "x.go"},
		},
		{
			name:   "gitignore negation re-includes a file",
			files:  []string{"debug.log", "important.log"},
			gitign: "*.log\n!important.log\n",
			args:   `{}`,
			want:   []string{"debug.log", "important.log"},
		},
		{
			name:    "anchored and double-star patterns",
			files:   []string{"anchored.txt", "sub/anchored.txt", "sub/a/tmp.txt", "sub/tmp.txt"},
			gitign:  "/anchored.txt\nsub/**/tmp.txt\n",
			args:    `{}`,
			want:    []string{"sub/", "  anchored.txt", "  a/"},
			notWant: []string{"tmp.txt"},
		},
		{
			name:    "default skipped directories",
			files:   []string{"node_modules/x.js", "vendor/y.go", "src/z.go"},
			args:    `{}`,
			want:    []string{"src/", "  z.go"},
			notWant: []string{"node_modules/", "vendor/", "x.js", "y.go"},
		},
		{
			name:  "max_entries truncates output",
			files: []string{"a.txt", "b.txt", "c.txt", "d.txt"},
			args:  `{"max_entries":2}`,
			want:  []string{"a.txt", "b.txt", "截断"},
			// os.ReadDir 按名字排序，c.txt / d.txt 必定被截断
			notWant: []string{"c.txt", "d.txt"},
		},
		{
			name:  "path selects a subdirectory",
			files: []string{"top.go", "sub/a.go", "sub/b/c.go"},
			args:  `{"path":"sub","max_depth":2}`,
			want:  []string{"a.go", "b/", "  c.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				writeTestFile(t, dir, f, "x")
			}
			if tc.gitign != "" {
				writeTestFile(t, dir, ".gitignore", tc.gitign)
			}
			out, err := execListTree(t, NewListTreeTool(dir), tc.args)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("output missing %q\n--- output ---\n%s", w, out)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(out, nw) {
					t.Errorf("output should not contain %q\n--- output ---\n%s", nw, out)
				}
			}
		})
	}
}

func TestListTreeTool_Execute_Errors(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "file.txt", "x")
	tool := NewListTreeTool(dir)

	cases := []struct {
		name       string
		args       string
		wantErrSub string
	}{
		{name: "path traversal", args: `{"path":"../../etc"}`, wantErrSub: "超出工作区范围"},
		{name: "file instead of directory", args: `{"path":"file.txt"}`, wantErrSub: "不是目录"},
		{name: "missing directory", args: `{"path":"nope"}`, wantErrSub: "读取目录失败"},
		{name: "malformed JSON", args: `not_json`, wantErrSub: "参数解析失败"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := execListTree(t, tool, tc.args)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Errorf("error %q should contain %q", err, tc.wantErrSub)
			}
		})
	}
}

// TestListTreeTool_SymlinkEscape 验证指向工作区外的符号链接不会被跟随，也不会泄漏其目标结构。
func TestListTreeTool_SymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, outside, "secret.txt", "s")
	writeTestFile(t, dir, "inside.txt", "x")

	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink not permitted: %v", err)
		}
		t.Fatal(err)
	}

	tool := NewListTreeTool(dir)
	out, err := execListTree(t, tool, `{}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(out, "escape") || strings.Contains(out, "secret.txt") {
		t.Errorf("outside symlink leaked into the tree:\n%s", out)
	}

	// 显式把 path 指向越界链接：必须被真实路径校验拒绝。
	if _, err := execListTree(t, tool, `{"path":"escape"}`); err == nil {
		t.Error("expected error for symlink escaping the workspace")
	}
}

// TestListTreeTool_GitignoreNestedOverridesParent 验证深层 .gitignore 的规则优先于浅层规则。
func TestListTreeTool_GitignoreNestedOverridesParent(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, ".gitignore", "*.gen.go\n")
	writeTestFile(t, dir, "a.gen.go", "x")
	writeTestFile(t, dir, "keep.go", "x")
	writeTestFile(t, dir, "sub/.gitignore", "!*.gen.go\n")
	writeTestFile(t, dir, "sub/b.gen.go", "x")

	out, err := execListTree(t, NewListTreeTool(dir), `{}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(out, "a.gen.go") {
		t.Errorf("root .gitignore should exclude a.gen.go:\n%s", out)
	}
	if !strings.Contains(out, "b.gen.go") {
		t.Errorf("sub/.gitignore should re-include b.gen.go:\n%s", out)
	}
	if !strings.Contains(out, "keep.go") {
		t.Errorf("keep.go should be listed:\n%s", out)
	}
}
