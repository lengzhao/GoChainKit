package account

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"
)

func readDoc(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../../docs", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAccountDocumentation(t *testing.T) {
	version := testEngine(t, "docs").Protocol().Version
	wire := Domain("docs").Version
	if wire != fmt.Sprint(TransactionVersion) {
		t.Fatalf("signing version %s differs from transaction version %d", wire, TransactionVersion)
	}
	for _, name := range []string{"execution-models.md", "sharding/data-structures.md", "sharding/protocol.md", "contract-vm.md"} {
		doc := readDoc(t, name)
		for _, want := range []string{"账户模型 v" + version, "账户交易 v" + wire} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s missing %q", name, want)
			}
		}
	}
	doc := readDoc(t, "sharding/system-contracts.md")
	var rows []string
	system.VisitMethods(func(id system.SystemContract, name string, gas uint64, p system.Policy) {
		mode := "交易、子调用"
		switch {
		case p.Has(system.SignedOnly):
			mode = "仅交易"
		case p.Has(system.NestedOnly):
			mode = "仅子调用"
		case p.Has(system.View):
			mode = "交易、子调用、查询"
		}
		cost := fmt.Sprint(gas)
		switch {
		case p.Has(system.Deployment):
			cost = "部署费表"
		case p.Has(system.Traversal):
			cost += " + 遍历"
		case p.Has(system.CreationCheck):
			cost += " + 成员数"
		}
		rows = append(rows, fmt.Sprintf("| %02d | %s | %s | %s |", id, name, mode, cost))
	})
	slices.Sort(rows)
	_, tail, ok := strings.Cut(doc, "| 合约编号 | 方法 | 调用范围 | Gas |\n|---|---|---|---|\n")
	table, _, end := strings.Cut(tail, "\n\n<!-- /methods -->")
	if want := strings.Join(rows, "\n"); !ok || !end || table != want {
		t.Errorf("update docs/sharding/system-contracts.md from registry:\n%s", want)
	}
}

func TestContractDocLinks(t *testing.T) {
	link := regexp.MustCompile(`\]\(([^#)[:space:]]+)(?:#[^)]*)?\)`)
	for _, name := range []string{"../README.md", "api.md", "interfaces.md", "package-layout.md", "execution-models.md", "contract-vm.md", "plans/2026-12-20-account-contracts.md", "sharding/*.md", "archive/*.md"} {
		files, err := filepath.Glob(filepath.Join("../../docs", name))
		if err != nil || len(files) == 0 {
			t.Fatalf("documentation path %s: %v", name, err)
		}
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for _, match := range link.FindAllStringSubmatch(string(data), -1) {
				if strings.Contains(match[1], ":") {
					continue
				}
				if _, err = os.Stat(filepath.Join(filepath.Dir(file), match[1])); err != nil {
					t.Errorf("%s: %v", file, err)
				}
			}
		}
	}
}
