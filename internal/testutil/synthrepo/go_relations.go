package synthrepo

// GoRelation is an expected call-site position in GoRelationsFixture.
type GoRelation struct {
	File, Caller, Target, Confidence string
	Line                             int
}

// GoRelationsFixture provides cross-package functions, typed/interface calls,
// values and same-package-name collisions with a known expected call list.
func GoRelationsFixture() (map[string]string, []GoRelation) {
	files := map[string]string{
		"go.mod": "module example.test/relations\n\ngo 1.27.0\n",
		"api/api.go": `package api
type I interface { M() }
type T struct{}
func (*T) M() {}
func NewT() *T { return &T{} }
func Target() {}
`,
		"client/use.go": `package cli
import a "example.test/relations/api"
func Run(p *a.T, i a.I) {
 a.Target()
 a.Target()
 p.M()
 i.M()
 x := a.NewT()
 x.M()
 unknown.Target()
 f := a.Target; _ = f
}
func Collision() { OnlyOther() }
`,
		"other/cli/other.go": "package cli\nfunc OnlyOther() {}\nfunc Target() {}\n",
	}
	return files, []GoRelation{
		{"client/use.go", "Run", "Target", "static", 4}, {"client/use.go", "Run", "Target", "static", 5},
		{"client/use.go", "Run", "T.M", "typed", 6}, {"client/use.go", "Run", "T.M", "dispatch", 7},
		{"client/use.go", "Run", "NewT", "static", 8}, {"client/use.go", "Run", "T.M", "typed", 9},
	}
}
