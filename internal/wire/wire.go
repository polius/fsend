// Package wire implements fsend's on-the-wire framing between peers.
//
// Two frame styles:
//   - Control frames (gob-encoded payloads) for session metadata, file
//     info, completion, errors. Used on the control stream.
//   - Data chunk frames (compact binary header) carry file bytes. Used on
//     the data stream. Transport integrity is the QUIC AEAD's job; each file
//     carries a BLAKE3 tree root for end-to-end verification.
//
// Both styles share the same 1-byte version prefix so a peer running an
// incompatible version can be detected immediately.
package wire

// ProtocolVersion is the newest wire protocol version this build speaks.
//
// v2: listing/classify negotiation replaces the per-file lockstep; the
// directory tar is gone.
// v3: CPace replaces SPAKE2, --password runs its own in-session PAKE, and
// both HELLOs carry a version range plus a capability bitmap, so later
// changes can be negotiated instead of forcing a lockstep upgrade. Chunks
// drop the per-chunk hash; files are verified by a block-tree root (see
// transfer/filehash.go), and segments can skip or restart a file.
//
// Negotiation rule for future versions: HELLO and HELLO_ACK frames carry
// MinProtocolVersion in their header so any supported peer can parse them;
// every later frame carries the negotiated version (see Stamp; the transfer
// layer marks its control stream Versioned once the hellos are exchanged).
// v4: CPaceOQUAKE replaces CPace and is the only authentication flow.
// v5: the share code is split into a 4-letter rendezvous room (sent to the
// server only as an opaque room ID) and a 6-letter PAKE secret; the pairing
// server speaks candidate lists instead of the old full-code slot scheme.
//
// When raising it, update transfer's
// TestSend_NewerBuildSettlesOnCurrentVersion.
const ProtocolVersion byte = 0x05

// MinProtocolVersion is the oldest wire protocol version this build speaks.
const MinProtocolVersion byte = 0x05

// Capability is a bit in the HELLO capability bitmap. Optional features
// within one protocol version are gated on both peers advertising the bit.
type Capability uint64

// Capabilities this build supports. New bits are appended; never reuse one.
const (
	// CapSkipReasons: the sender reads Decision.Reason, so the receiver
	// says why it refused an entry (a name its system can't create).
	CapSkipReasons Capability = 1 << 0
	// CapCompressedListing: the receiver accepts TypeListingBatchZ, the
	// listing batch compressed with zstd.
	CapCompressedListing Capability = 1 << 1
	// CapWriteRefusals: the sender reads a TransferResult in TRANSFER_ACK,
	// so the receiver reports the files it could not save once their
	// bytes had arrived (a name its filesystem refused at write time).
	CapWriteRefusals Capability = 1 << 2
	// CapPasswordPSK: the peer speaks the v2 password handshake, a
	// symmetric Argon2id + HMAC exchange instead of a second CPace run.
	// Both sides require it when a password is set; an old peer is
	// refused rather than falling back to CPace.
	CapPasswordPSK Capability = 1 << 3
	// CapVerifiedCount: the receiver reports, in its final ack, how many
	// files it verified against the sender's BLAKE3 roots. Without it the
	// sender can't tell how many files were checked (old receivers send
	// no count), so it simply omits the verification line.
	CapVerifiedCount Capability = 1 << 4
	// CapSymlinks: the peer accepts TypeEntrySymlink listing entries and
	// creates the links they describe. A sender with links to offer must
	// not send them to a peer without it (an old receiver refuses the
	// whole listing), so it refuses the pairing instead and says why.
	CapSymlinks Capability = 1 << 5

	// CapsSupported is the bitmap this build advertises.
	CapsSupported = CapSkipReasons | CapCompressedListing | CapWriteRefusals | CapPasswordPSK | CapVerifiedCount | CapSymlinks
)

// Has reports whether c includes every bit of want.
func (c Capability) Has(want Capability) bool { return c&want == want }

// Negotiate returns the highest version both ranges share, or false if
// the ranges don't overlap.
func Negotiate(peerMin, peerMax uint8) (uint8, bool) {
	hi := min(peerMax, uint8(ProtocolVersion))
	lo := max(peerMin, uint8(MinProtocolVersion))
	if peerMin == 0 || hi < lo {
		return 0, false
	}
	return hi, true
}

// MaxControlFrameSize bounds gob payload size on control frames. A
// listing batch (capped by maxListingBatchBytes) is the largest control
// frame in flight, so a modest limit is enough — and prevents a malicious
// peer from allocating unbounded memory.
const MaxControlFrameSize = 64 * 1024 // 64 KiB

// MaxChunkSize bounds the plaintext payload in a data CHUNK frame.
const MaxChunkSize = 1024 * 1024 // 1 MiB

// FrameType is the one-byte tag that identifies a frame on the control
// or data stream.
type FrameType uint8

// Control-stream frame types. Inline comments document the direction
// (sender → receiver or vice versa) and any preconditions.
const (
	TypeHello             FrameType = 0x01 // sender → receiver
	TypeHelloAck          FrameType = 0x02 // receiver → sender (carries accept/decline)
	TypePasswordChallenge FrameType = 0x03 // sender → receiver (only if HELLO.HasPassword): fresh nonce
	TypePasswordResponse  FrameType = 0x04 // receiver → sender: confirmation tag
	TypeListingBatch      FrameType = 0x05 // sender → receiver: gob []ListingEntry (repeated)
	TypeListingEnd        FrameType = 0x06 // sender → receiver: ends the listing
	TypeClassifyBatch     FrameType = 0x07 // receiver → sender: gob []Decision (repeated)
	TypeClassifyEnd       FrameType = 0x08 // receiver → sender: ends classification
	TypePasswordVerified  FrameType = 0x09 // sender → receiver: sender's confirmation tag (mutual)
	TypeTransferComplete  FrameType = 0x0A // sender → receiver
	TypeTransferAck       FrameType = 0x0B // receiver → sender: empty, or gob TransferResult (only with CapWriteRefusals)
	TypeVerifyRequest     FrameType = 0x0C // receiver → sender: gob []uint32 (--checksum)
	TypeVerifyResponse    FrameType = 0x0D // sender → receiver: gob []FileHash
	TypeListingBatchZ     FrameType = 0x0E // sender → receiver: zstd(gob []ListingEntry); only with CapCompressedListing
	TypeError             FrameType = 0xFE
)

// Data-stream frame types.
const (
	TypeChunk FrameType = 0x10
)

// TransferMode tells the receiver how to interpret the transfer.
type TransferMode uint8

// TransferMode values. ModeFiles runs the listing/classify negotiation;
// ModeStream is the stdin/--text exception: one unknown-length stream with
// no listing, no skip, no resume.
const (
	ModeFiles  TransferMode = 0
	ModeStream TransferMode = 1
)

// EntryType classifies one listing entry.
type EntryType uint8

// EntryType values. 2 was a symlink entry: no release ever sent one and
// every receiver since 1.10 refuses it as an attack. Never reuse it.
// EntrySymlink (3) is the negotiated replacement: it exists only for peers
// that both advertised CapSymlinks, and its target rides in LinkTarget.
const (
	EntryFile    EntryType = 0
	EntryDir     EntryType = 1
	EntrySymlink EntryType = 3
)

// Valid reports whether t is an entry type this protocol defines. A
// receiver refuses a listing with any other (Valid is the security check
// that used to reject symlink entries, and now rejects every unknown type).
// Whether an EntrySymlink is allowed at all is the caller's negotiation
// check: it is valid on the wire, not universally accepted.
func (t EntryType) Valid() bool { return t == EntryFile || t == EntryDir || t == EntrySymlink }

// DecisionAction is the receiver's per-entry verdict in the classify phase.
// The sender only learns what to do (send / skip / resume), never why.
type DecisionAction uint8

// DecisionAction values.
const (
	DecisionSend   DecisionAction = 0 // new, differing-and-overwrite, conflict-and-overwrite
	DecisionSkip   DecisionAction = 1 // identical, or kept (differ/conflict without consent)
	DecisionResume DecisionAction = 2 // valid partial; ResumeOffset/PrefixRoot set
)

// ErrorCode is the catalog of error codes carried in TypeError frames.
type ErrorCode uint16

// ErrorCode values reported in TypeError frames. Only the codes a peer
// actually emits live here — transfer.mapPeerError is the source of
// truth for what gets mapped to a user-facing error.
// Numeric values are kept stable so a peer running an older fsend can
// still recognise them; new codes get fresh numbers.
const (
	ErrCodeWrongPassword    ErrorCode = 2
	ErrCodeFileHashMismatch ErrorCode = 8
	ErrCodeProtocolError    ErrorCode = 10
	// ErrCodePartialMismatch — the receiver's partial does not match the
	// source. v3 senders restart the file instead (SegFlagRestart); kept so
	// the code is never reused.
	ErrCodePartialMismatch ErrorCode = 11
	// ErrCodeTargetExists — receiver refused to clobber an existing file
	// because the user did not pass --overwrite.
	ErrCodeTargetExists ErrorCode = 12
	// ErrCodeWriteFailed — receiver hit a local filesystem error (mkdir,
	// extract, …). Terminal for the sender: retrying won't fix the
	// receiver's disk.
	ErrCodeWriteFailed ErrorCode = 13
	// ErrCodePasswordRequired — sender demanded a password but the
	// receiver had none to offer (--quiet with no --password / FSEND_PASSWORD).
	// Distinct from ErrCodeWrongPassword: no attempt was ever made.
	ErrCodePasswordRequired ErrorCode = 14
	// ErrCodeCancelled — the peer cancelled deliberately (Ctrl-C).
	// Terminal: lets the survivor skip its retry budget instead of
	// misdiagnosing the teardown as a network drop.
	ErrCodeCancelled ErrorCode = 15
	// ErrCodeListingInvalid — the sender's listing was malformed (bad path,
	// duplicate, case-collision) or the data stream diverged from it.
	ErrCodeListingInvalid ErrorCode = 16
	// ErrCodeDeclined — the receiver declined at the accept prompt (after the
	// listing, so it can't ride on HELLO_ACK like the stream-mode decline).
	ErrCodeDeclined ErrorCode = 17
	// ErrCodeReadFailed — sender hit a local filesystem error reading the
	// source (open, read, hash). Terminal for the receiver: retrying won't
	// fix the sender's disk. Mirror of ErrCodeWriteFailed.
	ErrCodeReadFailed ErrorCode = 18
	// ErrCodeDiskFull — the receiver lacks the space for the transfer, or
	// ran out mid-write. Terminal: retrying won't free the receiver's disk.
	ErrCodeDiskFull ErrorCode = 19
	// ErrCodeTooManyEntries — the listing exceeds the receiver's entry cap.
	ErrCodeTooManyEntries ErrorCode = 20
)

// Chunk-frame flag bits (frame-level).
const (
	FlagCompressed = 1 << 0 // payload is zstd-compressed
)

// Segment flag bits (per-file within a chunk).
const (
	SegFlagEOF = 1 << 0 // last segment of this file; RootHash is set
	// SegFlagSkip abandons the file: the sender could not read it. Length
	// is 0; the receiver drops any partial and moves on.
	SegFlagSkip = 1 << 1
	// SegFlagRestart marks the first segment of a resumed file whose
	// partial did not match the source: the bytes start at offset 0.
	SegFlagRestart = 1 << 2
	// SegFlagChanged (with EOF) reports that the source changed while it
	// was read, so the copy may be torn.
	SegFlagChanged = 1 << 3
)
