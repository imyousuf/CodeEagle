package typescript

import "testing"

func TestImportedCallEvidence(t *testing.T) {
	for _, tt := range []struct{ name, source, qual string }{
		{"named_alias", "import { target as alias } from './lib';\nfunction run() { alias(); }\n", "alias"},
		{"namespace", "import * as lib from './lib';\nfunction run() { lib.target(); }\n", "lib"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewParser().ParseFile("service/src/client.ts", []byte(tt.source))
			if err != nil {
				t.Fatal(err)
			}
			for _, site := range r.CallSites {
				if site.Name == "target" && site.IsCall && site.ImportPath == "./lib" && site.Qual == tt.qual && site.QualKind == "import" && site.Line == 2 && site.Col > 0 && site.CallerID != "" {
					return
				}
			}
			t.Fatalf("missing positioned imported call: %+v", r.CallSites)
		})
	}
}

func TestTypedReceiversAndJSX(t *testing.T) {
	for _, tt := range []struct{ name, source, kind string }{
		{"parameter", "import { Client as C } from './client';\nfunction run(x: C) { x.send(); }", "param"},
		{"local", "import { Client as C } from './client';\nfunction run() { const x = new C(); x.send(); }", "local"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewParser().ParseFile("app.ts", []byte(tt.source))
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range r.CallSites {
				if s.Name == "send" {
					if s.QualKind != tt.kind || s.RecvType != "Client" || s.ImportPath != "./client" {
						t.Fatalf("receiver %+v", s)
					}
					return
				}
			}
			t.Fatalf("missing send %+v", r.CallSites)
		})
	}
	r, err := NewParser().ParseFile("app.tsx", []byte("import Comp from './Comp';\nfunction App() { return <Comp />; }"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.CallSites {
		if s.Kind == "jsx" && !s.IsCall && s.ImportPath == "./Comp" && s.Name == "default" && s.Line == 2 {
			return
		}
	}
	t.Fatalf("missing JSX: %+v", r.CallSites)
}

func TestShadowedImportsStayUnknown(t *testing.T) {
	for _, source := range []string{
		"import {target as alias} from './lib'; function f(alias: any) { alias(); }",
		"import {target as alias} from './lib'; function f() { alias(); const alias = 1; }",
		"import {target as alias} from './lib'; function f() { if(true) {var alias = 1;} alias(); }",
		"import {target as alias} from './lib'; const f = alias => alias();",
	} {
		r, err := NewParser().ParseFile("x.ts", []byte(source))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range r.CallSites {
			if s.IsCall && s.QualKind != "unknown" {
				t.Fatalf("shadowed import resolved %+v", s)
			}
		}
	}
}

func TestReassignedReceiverEvidence(t *testing.T) {
	r, err := NewParser().ParseFile("x.ts", []byte("import {Client} from './client'; function run() { let x = new Client(); x.send(); x = other; x.send(); x = new Client(); x.send(); }"))
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, s := range r.CallSites {
		if s.IsCall && s.Name == "send" {
			kinds = append(kinds, s.QualKind)
		}
	}
	if len(kinds) != 3 || kinds[0] != "local" || kinds[1] != "unknown" || kinds[2] != "local" {
		t.Fatalf("receiver evidence after reassignment: %v", kinds)
	}
}
