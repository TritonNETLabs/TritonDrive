// Package e2e holds tests that span layers: Layer 2 (crypto) running over the
// real Layer 1 stack (cache, redundancy, placement database, superblock and
// snapshots) on mock cloud providers and a mock KMS. It has no production
// code. The scenarios are listed in docs/architecture/layer2.md.
//
// As layers are added, tests that exercise them together belong here: each
// test drives the system through the topmost layer it covers and inspects
// the layers below only to inject faults or check invariants.
package e2e
