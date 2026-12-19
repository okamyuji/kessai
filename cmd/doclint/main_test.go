package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLintTree_LintsNestedMarkdownWithRootPrefixedPaths(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "a.md"), []byte("日本語 abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("日本語 abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := lintTree(root)
	if err != nil {
		t.Fatalf("lintTree: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("a.mdの半角スペースを検出していない")
	}
	for _, f := range got {
		if f.path != filepath.Join(root, "sub", "a.md") {
			t.Fatalf("想定外のパス: %s", f.path)
		}
	}
}

func TestLintTree_DoesNotReadSymlinkOutsideRoot(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(outside, []byte("日本語 abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link.md")); err != nil {
		t.Fatal(err)
	}

	got, err := lintTree(root)
	if err != nil {
		t.Fatalf("lintTree: %v", err)
	}
	if len(got) != 1 || got[0].severity != "Critical" || !strings.Contains(got[0].message, "読み取り失敗") {
		t.Fatalf("root外のファイルを読んだ: %+v", got)
	}
}

func TestLintTree_ReturnsErrorForMissingRoot(t *testing.T) {
	if _, err := lintTree(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("存在しないrootでエラーを返さない")
	}
}

func TestLintFile_ReportsEachRuleAndSkipsCodeAndHeadings(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []string
	}{
		{"強調", "これは**強調**です", []string{"High"}},
		{"文末のコロン", "次のとおりです：", []string{"Medium"}},
		{"先送りマーカー", "あとでTODOを片づける", []string{"Critical"}},
		{"境界の半角スペース", "日本語 abc", []string{"High"}},
		{"見出しは境界を見ない", "## 日本語 abc", nil},
		{"用語の揺れ", "Postgresを使う", []string{"High"}},
		{"正しい用語", "PostgreSQLを使う", nil},
		{"インラインコードは見ない", "値は`**TODO**`です", nil},
		{"URLは見ない", "参照はhttps://example.com/**TODO**です", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := lintFile("x.md", []byte(tc.line))
			if len(got) != len(tc.want) {
				t.Fatalf("件数 %d want %d: %+v", len(got), len(tc.want), got)
			}
			for i, f := range got {
				if f.severity != tc.want[i] || f.path != "x.md" || f.line != 1 {
					t.Fatalf("got %+v want severity %s", f, tc.want[i])
				}
			}
		})
	}
}

func TestLintFile_SkipsFencedBlockAndCountsLines(t *testing.T) {
	src := "本文\n```\n**TODO**\n```\n日本語 abc\n"
	got := lintFile("x.md", []byte(src))
	if len(got) != 1 || got[0].line != 5 {
		t.Fatalf("フェンス内を検査したか行番号が違う: %+v", got)
	}
}

func TestRun_ExitCodeFollowsSeverity(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    int
		summary string
	}{
		{"問題なし", "日本語の本文\n", 0, "Critical 0 / High 0 / Medium 0 / Low 0"},
		{"Mediumだけなら通す", "次のとおりです：\n", 0, "Critical 0 / High 0 / Medium 1 / Low 0"},
		{"Highで止める", "日本語 abc\n", 1, "Critical 0 / High 1 / Medium 0 / Low 0"},
		{"Criticalで止める", "TODOを残す\n", 1, "Critical 1 / High 0 / Medium 0 / Low 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "a.md"), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			if got := run([]string{root}, &out, &errOut); got != tc.want {
				t.Fatalf("終了コード %d want %d\n%s", got, tc.want, out.String())
			}
			if !strings.Contains(out.String(), tc.summary) {
				t.Fatalf("集計の行がない: %s", out.String())
			}
		})
	}
}

func TestRun_ReturnsTwoForMissingRoot(t *testing.T) {
	var out, errOut strings.Builder
	if got := run([]string{filepath.Join(t.TempDir(), "missing")}, &out, &errOut); got != 2 {
		t.Fatalf("終了コード %d want 2", got)
	}
	if !strings.Contains(errOut.String(), "walk error:") {
		t.Fatalf("エラーを出していない: %q", errOut.String())
	}
}

func TestRun_DefaultsToDocsDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("docs", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("docs", "a.md"), []byte("日本語 abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if got := run(nil, &out, &errOut); got != 1 || !strings.Contains(out.String(), filepath.Join("docs", "a.md")) {
		t.Fatalf("docsを既定にしていない: code=%d out=%s", got, out.String())
	}
}
