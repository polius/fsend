# Draft migration checklist

When a new `draft-vos-cfrg-pqpake` revision lands:

1. Read the diff. List every changed constant, label, encoding, message
   size, and transcript input.
2. Update `Revision` in `cpaceoquake.go`.
3. Update the draft-owned code:
   - `DST()` and the message codecs in `cpaceoquake.go`;
   - `EncodePublicContext` if Appendix C.1 changed;
   - the matching component package for CPace, Kemeleon,
     ML-BUA-sKEM, or OQUAKE changes.
4. Replace the Appendix E vectors in `testdata/` and update the vector
   tests. A vector mismatch is the first signal that the port is wrong.
5. Run the package tests, race detector, and fuzz targets. Run the
   opt-in differential corpus if the source PoC has been updated.
6. If the change is wire-incompatible, bump `suiteVersion` and the wire
   protocol version in `../quicconn`. Do not add a second suite or a
   fallback; fsend makes a hard cut.
7. Update `../quicconn/PAKE.md`, `docs/security.md`, and the changelog if
   the user-visible protocol changed.
8. Re-run `TestDraftPackagesDoNotImportFSend` and the full test suite.

Do not add a generic suite registry, negotiation layer, or dual-version
support for a single draft update. Update the one implementation and cut
over.
