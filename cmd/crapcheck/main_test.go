package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunGocyclo_ReportsComplexityWithoutReceiverAndSkipsTestFiles(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\ntype T struct{}\n\nfunc (t *T) Branch(a, b bool) int {\n\tif a && b {\n\t\treturn 1\n\t}\n\treturn 0\n}\n\nfunc Plain() {}\n"
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p_test.go"), []byte("package p\n\nfunc helper() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := runGocyclo([]string{"./" + dir + "/..."})
	// 複雑度の高い順に、すべての関数を返す
	if len(got) != 2 || got[1].name != "Plain" || got[1].complex != 1 {
		t.Fatalf("関数の一覧: %+v", got)
	}
	c := got[0]
	if c.name != "Branch" || c.pkg != "p" || c.complex != 3 || c.line != 5 || c.file != filepath.Join(dir, "p.go") {
		t.Fatalf("結果: %+v", c)
	}
}

// chdirToCoveredModule Halfの3ブロック中2ブロックを実行した、小さなモジュールへ移ります。
func chdirToCoveredModule(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.26\n",
		"p.go":       "package m\n\nfunc Half(b bool) int {\n\tif b {\n\t\treturn 1\n\t}\n\treturn 0\n}\n",
		coverProfile: "mode: set\nexample.com/m/p.go:3.24,4.7 1 1\nexample.com/m/p.go:4.7,6.3 1 1\nexample.com/m/p.go:7.2,7.10 1 0\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
}

func TestLoadCoverages_ReadsFunctionCoverageFromProfileInWorkingDir(t *testing.T) {
	chdirToCoveredModule(t)

	covs, err := loadCoverages()
	if err != nil {
		t.Fatalf("loadCoverages: %v", err)
	}
	if len(covs) != 1 {
		t.Fatalf("関数の数: %+v", covs)
	}
	c := covs[0]
	if c.function != "Half" || c.line != 3 || c.coverage < 0.66 || c.coverage > 0.67 {
		t.Fatalf("結果: %+v", c)
	}
}

func TestRun_ReportsCrapAndFailsAtThreshold(t *testing.T) {
	// Half: 複雑度2、coverが66.7%に丸めるので CRAP = 4*0.333^3 + 2 = 2.1477
	cases := []struct {
		name      string
		args      []string
		want      int
		wantOut   string
		wantErr   string
		forbidOut string
	}{
		{"閾値未満は通す", []string{"-path=.", "-threshold=2.148"}, 0, "2 0.667 2.148 m.Half p.go:3\n", "", "BAD"},
		{"閾値を超えたら止める", []string{"-path=.", "-threshold=2.147"}, 1, "m.Half p.go:3  BAD", "CRAP閾値 2.1 を超えた関数: 1件", ""},
		{"除外した接頭辞は数えない", []string{"-path=.", "-threshold=1", "-exclude-prefix=p.go"}, 0, "complexity coverage crap", "", "m.Half"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chdirToCoveredModule(t)
			var out, errOut strings.Builder
			if got := run(tc.args, &out, &errOut); got != tc.want {
				t.Fatalf("終了コード %d want %d\nout=%s\nerr=%s", got, tc.want, out.String(), errOut.String())
			}
			if !strings.Contains(out.String(), tc.wantOut) || !strings.Contains(errOut.String(), tc.wantErr) {
				t.Fatalf("out=%q err=%q", out.String(), errOut.String())
			}
			if tc.forbidOut != "" && strings.Contains(out.String(), tc.forbidOut) {
				t.Fatalf("出てはいけない %q が出た: %q", tc.forbidOut, out.String())
			}
		})
	}
}

func TestRun_CountsFunctionMissingFromProfileAsUncovered(t *testing.T) {
	chdirToCoveredModule(t)
	if err := os.WriteFile("q.go", []byte("package m\n\nfunc Q(b bool) int {\n\tif b {\n\t\treturn 1\n\t}\n\treturn 0\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if got := run([]string{"-path=.", "-threshold=100"}, &out, &errOut); got != 0 {
		t.Fatalf("終了コード %d: %s", got, errOut.String())
	}
	// カバレッジのない関数は0%として CRAP = 4*1 + 2 = 6
	if !strings.Contains(out.String(), "2 0.000 6.000 m.Q q.go:3") {
		t.Fatalf("out=%q", out.String())
	}
	// 閾値と同じ値は超過として数える
	out.Reset()
	if got := run([]string{"-path=.", "-threshold=6"}, &out, &errOut); got != 1 || !strings.Contains(out.String(), "m.Q q.go:3  BAD") {
		t.Fatalf("閾値ちょうどを通した: code=%d out=%q", got, out.String())
	}
}

func TestRun_ReturnsTwoWithoutProfile(t *testing.T) {
	t.Chdir(t.TempDir())
	var out, errOut strings.Builder
	if got := run(nil, &out, &errOut); got != 2 || !strings.Contains(errOut.String(), "coverage読込失敗") {
		t.Fatalf("code=%d err=%q", got, errOut.String())
	}
}

func TestRun_ReturnsTwoForUnknownFlag(t *testing.T) {
	var out, errOut strings.Builder
	if got := run([]string{"-nope"}, &out, &errOut); got != 2 {
		t.Fatalf("終了コード %d want 2", got)
	}
}
