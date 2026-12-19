package fixtures

// Domain layout for the cross-domain (越权) assertions #33 / #34 / #35 / #55.
//
// Two independent authorization domains are created, each with its own
// section and site tree. Assertions compute their expected id sets from these
// literals (via Dataset helpers), so a regression in the query/FK path cannot
// "prove itself right" by returning the same wrong data on both sides.
const (
	// DomA is the caller's own domain in every cross-domain assertion.
	DomA = "dom:1001"
	// DomB is the foreign domain whose rows must never leak.
	DomB = "dom:1002"

	// SectionA / SectionB are the section_code values carried on resources,
	// sites, status history and the alert-scope projection.
	SectionA = "G3"
	SectionB = "G4"
)

// Domain is one dom plus its site tree coordinates.
type Domain struct {
	Dom         string
	SectionCode string
	// SectionSiteCode is the 路段 site; StationSiteCode is the 收费站 child.
	SectionSiteCode string
	StationSiteCode string
	NameZh          string
	// NetPrefix is the /16 used to build deterministic resource IPs.
	NetPrefix string
}

// DomainA / DomainB are the two seeded domains.
var (
	DomainA = Domain{
		Dom:             DomA,
		SectionCode:     SectionA,
		SectionSiteCode: "SEC-G3",
		StationSiteCode: "SITE-G3-TOLL-01",
		NameZh:          "G3 路段 A 处",
		NetPrefix:       "10.20",
	}
	DomainB = Domain{
		Dom:             DomB,
		SectionCode:     SectionB,
		SectionSiteCode: "SEC-G4",
		StationSiteCode: "SITE-G4-TOLL-01",
		NameZh:          "G4 路段 B 处",
		NetPrefix:       "10.30",
	}
)

// Domains returns the two seeded domains in a stable order (A first).
func Domains() []Domain { return []Domain{DomainA, DomainB} }

// DomainOf returns the Domain descriptor for a dom string.
func DomainOf(dom string) (Domain, bool) {
	for _, d := range Domains() {
		if d.Dom == dom {
			return d, true
		}
	}
	return Domain{}, false
}
