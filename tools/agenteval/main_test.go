package main

import "testing"

func TestManifestIdentityRefusesDrift(t *testing.T) {
	original := Manifest{HEAD: "1e11f2f", BinarySHA256: "abc", Repo: "/copy", Home: "/index", Config: "/index/config.yaml"}
	if e := sameIdentity(original, original); e != nil {
		t.Fatal(e)
	}
	mutations := []func(*Manifest){func(m *Manifest) { m.HEAD = "other" }, func(m *Manifest) { m.BinarySHA256 = "other" }, func(m *Manifest) { m.Repo = "other" }, func(m *Manifest) { m.Home = "other" }, func(m *Manifest) { m.Config = "other" }}
	for _, mutate := range mutations {
		m := original
		mutate(&m)
		if sameIdentity(original, m) == nil {
			t.Fatalf("accepted drift %+v", m)
		}
	}
}
