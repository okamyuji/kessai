// doclint は docs 配下の設計文書に対する機械チェックのSSOTである。
// ルールを追加・変更したら docs/_quality/STYLE_GUIDE.md を同じ変更で更新すること。
package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type finding struct {
	severity string
	path     string
	line     int
	message  string
}

var (
	// 全角(かな・カナ・漢字・句読点)と半角英数の境界にある半角スペース
	jpClass    = `[ぁ-んァ-ヿ一-鿿、。]`
	boundaryRe = regexp.MustCompile(jpClass + ` [0-9A-Za-z]|[0-9A-Za-z] ` + jpClass)
	// 日本語文末のコロン
	colonEndRe = regexp.MustCompile(`[ぁ-ん一-鿿ァ-ヿ][:：]\s*$`)
	// アスタリスク2つの強調
	emphasisRe = regexp.MustCompile(`\*\*`)
	// 先送りマーカー
	tbdRe = regexp.MustCompile(`(?i)\bTBD\b|\bTODO\b|後で決める|未定とする|将来検討`)
	// 見出し・ラベル行(境界スペース検査の対象外)
	headingRe = regexp.MustCompile(`^#{1,6}\s|^作成日|^ステータス`)
	fenceRe   = regexp.MustCompile("^\\s*```")
	// 用語統一: 検出は文脈ガード付き(katakana/kanji複合語内では発火しない)
	termRules = []struct {
		re        *regexp.Regexp
		canonical string
	}{
		{regexp.MustCompile(`(?i)argon2(?:[^i]|$)`), "Argon2id"},
		{regexp.MustCompile(`(?i)postgres(?:[^q]|$)`), "PostgreSQL"},
	}
)

func lintFile(path string, data []byte) []finding {
	var fs []finding
	inFence := false
	for i, line := range strings.Split(string(data), "\n") {
		n := i + 1
		if fenceRe.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		// インラインコード・URLは引用・識別子なので全ルールの検査対象から除外する
		stripped := regexp.MustCompile("`[^`]*`").ReplaceAllString(line, "")
		stripped = regexp.MustCompile(`https?://\S+`).ReplaceAllString(stripped, "")
		if emphasisRe.MatchString(stripped) {
			fs = append(fs, finding{"High", path, n, "アスタリスク2つの強調は使わない"})
		}
		if colonEndRe.MatchString(line) {
			fs = append(fs, finding{"Medium", path, n, "日本語文末のコロンは使わない"})
		}
		if tbdRe.MatchString(stripped) {
			fs = append(fs, finding{"Critical", path, n, "先送りマーカー(TBD/TODO/後で決める/未定とする/将来検討)は残さない"})
		}
		if !headingRe.MatchString(line) && boundaryRe.MatchString(stripped) {
			fs = append(fs, finding{"High", path, n, "日本語と英数字の境界に半角スペースを入れない: " + boundaryRe.FindString(stripped)})
		}
		for _, tr := range termRules {
			if tr.re.MatchString(stripped) && !strings.Contains(stripped, tr.canonical) {
				fs = append(fs, finding{"High", path, n, "用語統一: " + tr.canonical + " を使う"})
			}
		}
	}
	return fs
}

// lintTree root配下の.mdを検査します。os.Rootで開くので、root外を指すシンボリックリンクは読みません。
func lintTree(root string) ([]finding, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	fsys := r.FS()
	var all []finding
	err = fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(name, ".md") {
			return nil
		}
		path := filepath.Join(root, name)
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			all = append(all, finding{"Critical", path, 0, "読み取り失敗: " + err.Error()})
			return nil
		}
		all = append(all, lintFile(path, data)...)
		return nil
	})
	return all, err
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run 終了コードを返します。Critical/Highがあれば1、走査に失敗すれば2です。
func run(args []string, stdout, stderr io.Writer) int {
	root := "docs"
	if len(args) > 0 {
		root = args[0]
	}
	all, err := lintTree(root)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "walk error:", err)
		return 2
	}
	counts := map[string]int{}
	for _, f := range all {
		counts[f.severity]++
		_, _ = fmt.Fprintf(stdout, "[%s] %s:%d %s\n", f.severity, f.path, f.line, f.message)
	}
	_, _ = fmt.Fprintf(stdout, "Critical %d / High %d / Medium %d / Low %d\n",
		counts["Critical"], counts["High"], counts["Medium"], counts["Low"])
	if counts["Critical"] > 0 || counts["High"] > 0 {
		return 1
	}
	return 0
}
