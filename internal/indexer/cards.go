package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/layers/cards"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
	"time"
)

const SummaryPromptVersion = "package-1"

type PackageCard = cards.PackageCard

func BuildPackageCard(nodes []*graph.Node, readme string, importers []string) PackageCard {
	return cards.BuildPackageCard(nodes, readme, importers)
}

func digest(v any) string { b, _ := json.Marshal(v); return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

type SummaryRecord struct {
	Card                                                           PackageCard
	Text, SurfaceDigest, BodyDigest, PromptVersion, Model, Version string
	GeneratedAt                                                    time.Time
}
type SurfaceDelta struct {
	Added, Removed, Resignatured                []string
	DocChanged, READMEChanged, EndpointsChanged bool
}

func (d SurfaceDelta) Size() int {
	n := len(d.Added) + len(d.Removed) + len(d.Resignatured)
	if d.DocChanged {
		n++
	}
	if d.READMEChanged {
		n++
	}
	if d.EndpointsChanged {
		n++
	}
	return n
}

type SummaryDecision struct {
	Stale, Queue, LowPriority bool
	StaleSince                time.Time
	Delta                     SurfaceDelta
}

func DecideSummary(card PackageCard, old *SummaryRecord, prompt, model string, now time.Time) SummaryDecision {
	if old == nil {
		return SummaryDecision{Stale: true, Queue: true, StaleSince: now}
	}
	d := SummaryDecision{}
	if old.PromptVersion != prompt || old.Model != model {
		d.Stale = true
		d.Queue = true
		d.LowPriority = true
		d.StaleSince = now
		return d
	}
	if old.SurfaceDigest == card.SurfaceDigest() {
		return d
	}
	d.Stale = true
	d.StaleSince = now
	for name, sig := range card.Signatures {
		if prev, ok := old.Card.Signatures[name]; !ok {
			d.Delta.Added = append(d.Delta.Added, name)
		} else if prev != sig {
			d.Delta.Resignatured = append(d.Delta.Resignatured, name)
		}
	}
	for name := range old.Card.Signatures {
		if _, ok := card.Signatures[name]; !ok {
			d.Delta.Removed = append(d.Delta.Removed, name)
		}
	}
	sort.Strings(d.Delta.Added)
	sort.Strings(d.Delta.Removed)
	sort.Strings(d.Delta.Resignatured)
	d.Delta.DocChanged = card.Doc != old.Card.Doc
	d.Delta.READMEChanged = card.README != old.Card.README
	d.Delta.EndpointsChanged = digest(card.Endpoints) != digest(old.Card.Endpoints)
	changed := len(d.Delta.Added) + len(d.Delta.Removed) + len(d.Delta.Resignatured)
	d.Queue = d.Delta.DocChanged || d.Delta.READMEChanged || d.Delta.EndpointsChanged || changed >= 3 || (len(d.Delta.Added)+len(d.Delta.Removed))*10 >= max(1, len(old.Card.Signatures))
	return d
}
