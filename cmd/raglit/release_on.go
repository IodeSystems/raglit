//go:build release

package main

import _ "embed"

// releaseBuild marks a binary built by the release workflow (-tags release).
// doctor tells it from a `go install` build by this, since both lack a
// checkout and the update path differs: a download, not `go install`.
const releaseBuild = true

// releaseManifestURL is where a release build looks for the newest release's
// signed manifest; its signature is beside it, + ".minisig". Only release
// builds carry a download location (releaseupdate.go).
const releaseManifestURL = "https://github.com/IodeSystems/raglit/releases/latest/download/raglit-manifest.json"

// releaseKey is the minisign public key the manifest must be signed with:
// dun's release key, so one owner key signs both (Carl 2026-11-04). Since
// v0.11.1 it is the new key, 0B8E69E68561D609; v0.11.1's manifest, signed
// with the old one (2CC27A171DE03D42), carries it as key_next, so daemons
// built before take it up too (internal/update, State.Keys).
//
//go:embed minisign.pub
var releaseKey string
