// Package acceptance holds the SRS 8.1 acceptance assertions (#1~#70) for the
// highway mechanical/electrical operations domain (mechops).
//
// Each assertion lives in its own *_test.go file and is annotated with the
// SRS row it implements, so the coverage of 8.1 can be audited by grepping for
// "SRS 8.1 #". Fixtures come from tests/mechops/fixtures; the dom A/B layout
// there is the single source of expected values for the cross-domain
// assertions.
package acceptance
