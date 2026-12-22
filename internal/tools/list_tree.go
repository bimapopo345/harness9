// 内置工具：ListTree（工作区目录树工具）。
//
// 一次调用返回工作区的目录结构，替代 agent 反复执行 ls / find 的多轮探索：
//  1. 沙箱边界（Sandbox Boundary）：path 参数经 safePath 校验；safePath 只做文本级
//     规范化，因此再解析一次符号链接，确保目标目录的真实路径仍在 workDir 内
//  2. .gitignore 感知：从 workDir 到目标目录逐层收集 .gitignore，按 git 语义过滤
//     （后匹配的规则优先、被排除的目录不再进入、支持 ! 取反与 ** 跨段通配）
//  3. 体积控制（Budget Guard）：max_depth + max_entries 双重上限，
//     防止巨型仓库占满 LLM 的上下文窗口（Context Window）
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ZhangShenao/harness9/v2/internal/schema"
)

const (
	// defaultTreeDepth / maxTreeDepth 限制递归层数（1 = 只列根目录的直接子项）。
	defaultTreeDepth = 3
	maxTreeDepth     = 20
	// defaultTreeEntries / maxTreeEntries 限制返回的条目总数。
	defaultTreeEntries = 200
	maxTreeEntries     = 5000
	// treeIndent 是每一层的缩进。
	treeIndent = "  "
)

// defaultSkippedDirs 是默认不列出的目录名：版本库元数据与常见构建 / 依赖产物目录。
var defaultSkippedDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true,
	"node_modules": true, "vendor": true, "dist": true, "build": true,
	"target": true, "__pycache__": true, ".venv": true,
}

// ListTreeTool 实现 BaseTool 接口，列出工作区内的目录树（只读文件名，不读文件内容）。
type ListTreeTool struct {
	workDir string
}

// NewListTreeTool 创建绑定到指定工作区的目录树工具。
func NewListTreeTool(workDir string) *ListTreeTool {
	return &ListTreeTool{workDir: filepath.Clean(workDir)}
}

// Name 返回工具标识符 "list_tree"。
func (t *ListTreeTool) Name() string { return "list_tree" }

// Definition 返回工具元信息，包含描述和 JSON Schema 参数定义。
func (t *ListTreeTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name: t.Name(),
		Description: "列出工作区的目录树（只返回目录与文件名，不返回文件内容）。" +
			"默认遵循 .gitignore，跳过 .git/ 与 node_modules、vendor、dist、build 等目录，" +
			"并用 max_depth（默认 3）与 max_entries（默认 200）限制输出体积。" +
			"适合在动手前一次性了解仓库结构，替代多轮 ls / find。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type":        "string",
					"description": "要列出的目录，相对工作区路径，如 src；默认工作区根目录",
				},
				"max_depth": map[string]interface{}{
					"type":        "integer",
					"description": fmt.Sprintf("递归层数上限（默认 %d，最大 %d）；1 表示只列该目录的直接子项", defaultTreeDepth, maxTreeDepth),
				},
				"max_entries": map[string]interface{}{
					"type":        "integer",
					"description": fmt.Sprintf("返回条目总数上限（默认 %d，最大 %d）", defaultTreeEntries, maxTreeEntries),
				},
			},
		},
	}
}

// listTreeArgs 定义 list_tree 工具的 JSON 参数结构。
type listTreeArgs struct {
	Path       string `json:"path,omitempty"`
	MaxDepth   int    `json:"max_depth,omitempty"`
	MaxEntries int    `json:"max_entries,omitempty"`
}

// Execute 遍历目标目录并返回缩进形式的目录树。
func (t *ListTreeTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input listTreeArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", fmt.Errorf("参数解析失败：%w", err)
	}

	root, err := safePath(t.workDir, input.Path)
	if err != nil {
		return "", err
	}
	realWorkDir, err := filepath.EvalSymlinks(t.workDir)
	if err != nil {
		return "", fmt.Errorf("解析工作区路径失败：%w", err)
	}
	if root, err = realPathWithin(realWorkDir, root); err != nil {
		return "", err
	}

	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("读取目录失败：%w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("'%s' 不是目录；读取文件内容请使用 read_file", input.Path)
	}

	rel, err := filepath.Rel(realWorkDir, root)
	if err != nil {
		return "", fmt.Errorf("解析相对路径失败：%w", err)
	}

	state := &treeState{
		ctx:        ctx,
		workDir:    realWorkDir,
		maxDepth:   clampTreeLimit(input.MaxDepth, defaultTreeDepth, maxTreeDepth),
		maxEntries: clampTreeLimit(input.MaxEntries, defaultTreeEntries, maxTreeEntries),
	}
	if err := state.walk(root, filepath.ToSlash(rel), 1, collectIgnoreRules(realWorkDir, filepath.ToSlash(rel))); err != nil {
		return "", err
	}

	if state.truncated {
		fmt.Fprintf(&state.sb, "\n...[已达 max_entries=%d 上限，结果被截断；请缩小 path 或按目录分层查看]...", state.maxEntries)
	}
	if state.written == 0 {
		return "（空目录：没有可列出的条目）", nil
	}
	return truncateOutput(state.sb.String()), nil
}

// clampTreeLimit 把未设置（<=0）的参数替换为默认值，并压到上限之内。
func clampTreeLimit(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// realPathWithin 解析符号链接后再次校验路径仍在工作区内：
// safePath 的前缀校验是文本级的，链接可能把目标目录指到工作区之外。
func realPathWithin(realWorkDir, abs string) (string, error) {
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("解析路径失败：%w", err)
	}
	if !pathWithin(realWorkDir, real) {
		return "", fmt.Errorf("路径 '%s' 超出工作区范围", abs)
	}
	return real, nil
}

// treeState 保存一次遍历的可变状态：已写条目数与是否被截断。
type treeState struct {
	ctx        context.Context
	workDir    string
	maxDepth   int
	maxEntries int
	written    int
	truncated  bool
	sb         strings.Builder
}

// walk 列出目录 dir 下的条目。depth 为这些条目的层级（1 = 起始目录的直接子项），
// rel 为 dir 相对工作区的斜杠路径，rules 为从工作区根到 dir 累积的忽略规则。
func (s *treeState) walk(dir, rel string, depth int, rules []ignoreRule) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if depth == 1 {
			return fmt.Errorf("读取目录失败：%w", err)
		}
		// 子目录不可读（权限等）时标注后继续，不让单个目录中断整棵树。
		fmt.Fprintf(&s.sb, "%s%s\n", strings.Repeat(treeIndent, depth-1), "（无法读取："+err.Error()+"）")
		return nil
	}

	for _, entry := range entries {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		childRel := name
		if rel != "" && rel != "." {
			childRel = rel + "/" + name
		}
		// DirEntry 来自 lstat：符号链接既不是文件也不是目录，且不跟随，避免目录环。
		if entry.Type()&os.ModeSymlink != 0 {
			// 只列出指向工作区内的链接，防止借链接名泄漏工作区外的结构。
			target, err := filepath.EvalSymlinks(filepath.Join(dir, name))
			if err != nil || !pathWithin(s.workDir, target) {
				continue
			}
		}
		isDir := entry.IsDir()
		if isDir && defaultSkippedDirs[name] {
			continue
		}
		if isIgnored(rules, childRel, isDir) {
			continue
		}
		if s.written >= s.maxEntries {
			s.truncated = true
			return nil
		}
		s.written++
		s.sb.WriteString(strings.Repeat(treeIndent, depth-1))
		s.sb.WriteString(name)
		if isDir {
			s.sb.WriteString("/")
		}
		s.sb.WriteString("\n")

		if !isDir || depth >= s.maxDepth {
			continue
		}
		childRules := rules
		if data, err := os.ReadFile(filepath.Join(dir, name, ".gitignore")); err == nil {
			// 复制后再追加：rules 切片与其父层共享底层数组，原地 append 会串改兄弟目录的规则。
			childRules = append(append([]ignoreRule(nil), rules...), parseIgnoreRules(childRel, string(data))...)
		}
		if err := s.walk(filepath.Join(dir, name), childRel, depth+1, childRules); err != nil {
			return err
		}
		if s.truncated {
			return nil
		}
	}
	return nil
}

// ignoreRule 是一条来自 .gitignore 的匹配规则。
type ignoreRule struct {
	base     string // .gitignore 所在目录相对工作区的斜杠路径（根目录为空）
	pattern  string
	negate   bool
	dirOnly  bool
	anchored bool // 模式含 '/'（末尾斜杠除外）时相对 .gitignore 所在目录锚定
}

// collectIgnoreRules 依次读取工作区根到目标目录每一层的 .gitignore。
// 深层规则排在后面，按"后匹配优先"自然覆盖浅层规则，与 git 的优先级一致。
func collectIgnoreRules(workDir, relDir string) []ignoreRule {
	var parts []string
	if relDir != "" && relDir != "." {
		parts = strings.Split(relDir, "/")
	}
	var rules []ignoreRule
	dir := workDir
	for i := 0; ; i++ {
		if data, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err == nil {
			rules = append(rules, parseIgnoreRules(strings.Join(parts[:i], "/"), string(data))...)
		}
		if i == len(parts) {
			return rules
		}
		dir = filepath.Join(dir, parts[i])
	}
}

// parseIgnoreRules 解析一个 .gitignore 文件的内容，base 是该文件所在目录相对工作区的斜杠路径。
func parseIgnoreRules(base, content string) []ignoreRule {
	var rules []ignoreRule
	for _, line := range strings.Split(content, "\n") {
		if rule, ok := parseIgnoreLine(base, strings.TrimSuffix(line, "\r")); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

// parseIgnoreLine 解析单行规则；空行、注释与空模式返回 ok=false。
func parseIgnoreLine(base, line string) (ignoreRule, bool) {
	line = trimUnescapedTrailingSpaces(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false
	}
	rule := ignoreRule{base: base}
	switch {
	case strings.HasPrefix(line, "!"):
		rule.negate = true
		line = line[1:]
	case strings.HasPrefix(line, `\#`), strings.HasPrefix(line, `\!`):
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		rule.dirOnly = true
		line = strings.TrimSuffix(line, "/")
	}
	if strings.HasPrefix(line, "/") {
		rule.anchored = true
		line = line[1:]
	}
	if strings.Contains(line, "/") {
		rule.anchored = true
	}
	if line == "" {
		return ignoreRule{}, false
	}
	rule.pattern = line
	return rule, true
}

// trimUnescapedTrailingSpaces 去掉未转义的尾随空格（git 规则：`\ ` 表示字面空格）。
func trimUnescapedTrailingSpaces(s string) string {
	for strings.HasSuffix(s, " ") && !strings.HasSuffix(s, `\ `) {
		s = s[:len(s)-1]
	}
	return s
}

// match 判断相对工作区的路径 rel 是否命中该规则。
func (r ignoreRule) match(rel string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	if r.base != "" {
		if !strings.HasPrefix(rel, r.base+"/") {
			return false
		}
		rel = rel[len(r.base)+1:]
	}
	pattern := r.pattern
	if !r.anchored {
		// 不含 '/' 的模式匹配任意层级下的同名条目。
		pattern = "**/" + pattern
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(rel, "/"))
}

// isIgnored 按顺序应用规则，后匹配的规则优先（! 取反即依赖此语义）。
func isIgnored(rules []ignoreRule, rel string, isDir bool) bool {
	ignored := false
	for _, rule := range rules {
		if rule.match(rel, isDir) {
			ignored = !rule.negate
		}
	}
	return ignored
}

// matchSegments 按路径段匹配 gitignore 模式：'**' 跨任意多段，其余段用 path.Match 通配。
func matchSegments(pattern, name []string) bool {
	if len(pattern) == 0 {
		return len(name) == 0
	}
	if pattern[0] == "**" {
		for i := 0; i <= len(name); i++ {
			if matchSegments(pattern[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	if ok, err := path.Match(pattern[0], name[0]); err != nil || !ok {
		return false
	}
	return matchSegments(pattern[1:], name[1:])
}
