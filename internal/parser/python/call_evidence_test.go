package python

import (
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestDecoratedDefinitionPosition(t *testing.T) {
	r, err := NewParser().ParseFile("decorated.py", []byte("@first\n@second(1)\ndef target():\n    pass\n\nclass C:\n    @staticmethod\n    def method():\n        target()\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		line int
		kind graph.NodeType
	}{{"target", 3, graph.NodeFunction}, {"method", 8, graph.NodeMethod}} {
		found := false
		for _, n := range r.Nodes {
			if n.Name == tt.name && n.Type == tt.kind {
				found = true
				if n.Line != tt.line {
					t.Errorf("%s line=%d want%d", tt.name, n.Line, tt.line)
				}
			}
		}
		if !found {
			t.Errorf("missing definition %s", tt.name)
		}
	}
}

func TestImportedCallEvidence(t *testing.T) {
	for _, tt := range []struct{ name, source, module, qual string }{
		{"from_alias", "from pkg.lib import target as alias\ndef run():\n    alias()\n", "pkg.lib", "alias"},
		{"module_alias", "import pkg.lib as lib\ndef run():\n    lib.target()\n", "pkg.lib", "lib"},
		{"relative", "from .lib import target\ndef run():\n    target()\n", ".lib", "target"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewParser().ParseFile("service/pkg/client.py", []byte(tt.source))
			if err != nil {
				t.Fatal(err)
			}
			for _, site := range r.CallSites {
				if site.Name == "target" && site.IsCall && site.ImportPath == tt.module && site.Qual == tt.qual && site.QualKind == "import" && site.Line == 3 && site.Col > 0 && site.CallerID != "" {
					return
				}
			}
			t.Fatalf("missing positioned imported call: %+v", r.CallSites)
		})
	}
}

func TestReceiverAndScopeEvidence(t *testing.T) {
	for _, tt := range []struct{ name, source, kind, typ, module string }{
		{"parameter", "from lib import Backend as B\ndef run(x: B):\n    x.send()\n", "param", "Backend", "lib"},
		{"local", "from lib import Backend\ndef run():\n    x = Backend()\n    x.send()\n", "local", "Backend", "lib"},
		{"init_field", "from lib import Backend\nclass C:\n    def __init__(self):\n        self.x = Backend()\n    def run(self):\n        self.x.send()\n", "recv_field", "Backend", "lib"},
		{"annotated_field", "from lib import Backend\nclass C:\n    x: Backend\n    def run(self):\n        self.x.send()\n", "recv_field", "Backend", "lib"},
		{"unknown", "def run(x):\n    x.send()\n", "unknown", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewParser().ParseFile("svc/test.py", []byte(tt.source))
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range r.CallSites {
				if s.IsCall && s.Name == "send" {
					if s.QualKind != tt.kind || s.RecvType != tt.typ || s.ImportPath != tt.module {
						t.Fatalf("receiver %+v", s)
					}
					return
				}
			}
			t.Fatalf("missing send: %+v", r.CallSites)
		})
	}
	for _, source := range []string{
		"from lib import target as alias\ndef run(alias):\n    alias()\n",
		"from lib import target as alias\ndef run():\n    alias()\n    alias = None\n",
		"from lib import target as alias\ndef run():\n    for alias in values:\n        alias()\n",
		"from lib import target as alias\ndef run():\n    alias()\n    def alias():\n        pass\n",
	} {
		r, err := NewParser().ParseFile("svc/test.py", []byte(source))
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

func TestLoopInvalidatesReceiverEvidence(t *testing.T) {
	r, err := NewParser().ParseFile("x.py", []byte("def run():\n    x = Backend()\n    for x in values:\n        x.send()\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, site := range r.CallSites {
		if site.Name == "send" {
			if site.QualKind != "unknown" || site.RecvType != "" {
				t.Fatalf("stale loop receiver: %+v", site)
			}
			return
		}
	}
	t.Fatal("missing loop call")
}
