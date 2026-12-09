package parsecache

import (
	"context"
	"reflect"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
)

func TestCallSiteBindingsSurviveCache(t *testing.T) {
	c := testCache(t)
	k := key()
	k.ParserVersion = parser.ClassifiedVersion(parser.LangGo)
	src := []byte("package p\nimport d \"example.org/dep\"\nfunc Caller(p *d.T){ p.M(); p.M(); f := d.Target; _ = f }\n")
	entry, hit, err := c.Parse(context.Background(), k, golang.NewParser(), src)
	if err != nil || hit {
		t.Fatalf("parse %v %v", hit, err)
	}
	var sites []Binding
	for _, b := range entry.References {
		if b.Kind == "call" || b.Kind == "reference" {
			sites = append(sites, b)
		}
	}
	if len(sites) != 3 {
		t.Fatalf("sites %+v", sites)
	}
	for _, node := range entry.Nodes {
		if _, ok := node.Properties["call_sites"]; ok {
			t.Fatal("cache graph nodes must not carry call-site metadata")
		}
	}
	a, b, v := sites[0], sites[1], sites[2]
	if a.Line != 3 || a.Col == 0 || a.Col == b.Col || a.Qual != "p" || a.QualKind != "param" || a.RecvType != "*d.T" || a.ImportPath != "example.org/dep" || v.Kind != "reference" {
		t.Fatalf("site metadata %+v", sites)
	}
	cached, hit, err := c.Get(context.Background(), k)
	if err != nil || !hit || !reflect.DeepEqual(entry, cached) {
		t.Fatalf("cache roundtrip %v %v", hit, err)
	}
}

func TestPC2OnlyReparsesLegacyGo(t *testing.T) {
	if string(valueMagic) != "PC\x02" {
		t.Fatalf("expected PC2 header, got %q", valueMagic)
	}
	for _, lang := range []parser.Language{parser.LangGo, parser.LangPython, parser.LangTypeScript} {
		t.Run(string(lang), func(t *testing.T) {
			c := testCache(t)
			k := key()
			k.ParserVersion = string(lang) + "/classified-v1"
			old := &Entry{FilePath: k.Path, Language: lang}
			data, err := encode(old, k.Path)
			if err != nil {
				t.Fatal(err)
			}
			data[2] = 1
			raw, err := k.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			if err = c.db.Update(func(tx *badger.Txn) error { return tx.Set(raw, data) }); err != nil {
				t.Fatal(err)
			}
			if got, hit, e := c.Get(context.Background(), k); e != nil || !hit || got.Language != lang {
				t.Fatalf("legacy snapshot unreadable: hit=%v err=%v", hit, e)
			}
			calls := 0
			_, hit, err := c.GetOrParse(context.Background(), k, func(context.Context) (*Entry, error) { calls++; return old, nil })
			if err != nil {
				t.Fatal(err)
			}
			if lang == parser.LangGo {
				if hit || calls != 1 {
					t.Fatalf("old Go must reparse: hit=%v calls=%d", hit, calls)
				}
			} else if !hit || calls != 0 {
				t.Fatalf("unrelated language reparse: hit=%v calls=%d", hit, calls)
			}
		})
	}
	if parser.ClassifiedVersion(parser.LangGo) != "go/classified-v2" || parser.ClassifiedVersion(parser.LangPython) != "python/classified-v1" || parser.ClassifiedVersion(parser.LangTypeScript) != "typescript/classified-v1" {
		t.Fatal("Go bump invalidates unrelated languages")
	}
}
