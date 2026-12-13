// Package kemeleon implements the Kemeleon encoding of ML-KEM-1024
// encapsulation keys (draft-irtf-cfrg-kemeleon-02, Section 4.2) in the
// profile that draft-vos-cfrg-pqpake needs: statistical distance
// t = 132, four polynomials of 391 bytes, and 36 secret coin bytes per
// polynomial.
//
// It is a port of the C reference at
// https://github.com/afonsoarriaga/kemeleon (Apache-2.0), which passes
// the draft-vos-cfrg-pqpake Appendix E.1 vectors. The float-free,
// fixed-width shape is deliberate: this is the constant-time Kemeleon
// component, and its whole purpose is to avoid a validity oracle over
// the code.
//
// This is an independent implementation. It imports no third-party PAKE
// library and vendors no protocol code: `draft-vos-cfrg-pqpake` is the
// specification, not a dependency.
//
// # Constant-time posture
//
// Every loop bound is a public constant. Carries are propagated without
// branches, the padding draw uses a uniform reduction instead of a
// rejection loop, and no table is indexed by a coefficient or a coin.
// The only branch in EncodeEk tests whether an input coefficient is
// invalid; the encapsulation key is public, but the check is built with
// a mask so the work before it does not depend on the value.
//
// # Status
//
// This package is not audited. It is part of the default CPaceOQUAKE auth path.
// The Kemeleon acceptance checks (Appendix E.1.2, Python/C/Zig
// differentials, dudect with controls, and an assembly inspection) are
// recorded in GATE1.md. They are evidence, not an audit; v1.22.0 ships
// with the audit gap accepted and documented in docs/security.md. See
// README.md in this directory.
package kemeleon

import "errors"

const (
	// Degree is n, the number of coefficients in one polynomial.
	Degree = 256
	// ParamK is the number of polynomials in an ML-KEM-1024 key.
	ParamK = 4
	// PolynomialBytes is the encoded width of one polynomial,
	// (2996 + t) / 8 with t = 132.
	PolynomialBytes = 391
	// EncapsulationKeyBytes is the ML-KEM-1024 encapsulation-key size.
	EncapsulationKeyBytes = 384*ParamK + 32 // 1568
	// EncodedKeyBytes is the Kemeleon output size, four polynomials
	// plus the 32-byte public seed rho.
	EncodedKeyBytes = PolynomialBytes*ParamK + 32 // 1596
	// CoinBytes is the secret randomness EncodeEk consumes.
	CoinBytes = 36 * ParamK // 144

	statDistance     = 132
	encodedBits      = 2996 + statDistance // 3128
	encodedLimbs     = encodedBits/32 + 1  // 98
	qnLimbs          = 94
	multiplierBits   = statDistance + 1           // 133
	multiplierLimbs  = (multiplierBits + 31) / 32 // 5
	coinBytesPerPoly = CoinBytes / ParamK         // 36
	coinLimbs        = coinBytesPerPoly / 4       // 9
	keyOffset        = (332 - statDistance) / 8   // 25
	modulus          = 3329
)

// ErrInvalidKey reports an encapsulation key with a 12-bit coefficient
// outside [0, q). Such a key is not a valid ML-KEM key.
var ErrInvalidKey = errors.New("kemeleon: encapsulation key coefficient out of range")

// ErrSize reports a buffer of the wrong length.
var ErrSize = errors.New("kemeleon: wrong buffer size")

// qn is q^n = 3329^256 in little-endian 32-bit limbs.
var qn = [qnLimbs]uint32{
	0x2b8d0001, 0x33141f1b, 0x935d5257, 0x9fc497af, 0x067ac0a8, 0x23b03734,
	0x4247c5d3, 0xec91fcdf, 0x547f1fdf, 0x0b8427e2, 0xc2456fa2, 0xf2c12d57,
	0x64acc3fb, 0x4b70f019, 0xce95a6bf, 0x80a87e67, 0x918ea0b2, 0x269cea0f,
	0x2baeb4f1, 0x94b9e640, 0x9010cb83, 0xc5010133, 0x92464b63, 0xdc1e7348,
	0x03088b19, 0x12be94b5, 0xd7213d1a, 0xd76d00c5, 0xf30ec955, 0x8f2a2ca2,
	0x5ec1af98, 0xcc49da82, 0x6a6b2d7f, 0x78355fc4, 0x9275bb13, 0x3766ab0e,
	0xe32ed45d, 0x0c1b9801, 0x2fffec54, 0x6da21b13, 0x0df8adff, 0xdf8826e8,
	0xa439734e, 0x27b8e07c, 0x8b40ea5f, 0xb3ba7cfd, 0x9ddaade1, 0x91da1596,
	0xacfbed50, 0x4864e4ac, 0x9de56568, 0x18e9e6f1, 0x96b52407, 0x948d9ef8,
	0x4d8df0b2, 0x538aba6f, 0xf6f665ea, 0x5478eb61, 0x1ec253b5, 0xffa4603f,
	0x2c890563, 0x90d4489a, 0xfc3e84ca, 0x2a960e06, 0x67b71b44, 0x04c664f5,
	0x6e258247, 0xa6b4c943, 0xc60a0322, 0x520faab2, 0xcf7263ea, 0x3d99f610,
	0xe531ea62, 0xc08d293a, 0xb20783ba, 0x4f65f816, 0x493949d9, 0xc64f2035,
	0x79146769, 0x23d33ab5, 0xac3619f1, 0x49a046e3, 0x7067ca91, 0x2e4c864a,
	0x06da8007, 0x831a046b, 0x62241e5e, 0x0a3b8325, 0xc3fe3756, 0x725db189,
	0xcdcfb0eb, 0xc04f3221, 0xb00125ff, 0x000abac8,
}

// kr is floor(2^3328 / q^n), little-endian. The low keyOffset bytes
// hold the part of the quotient below 2^encodedBits; Kemeleon uses the
// bytes from keyOffset on, which is floor(2^encodedBits / q^n).
var kr = [42]byte{
	0x22, 0x09, 0xc2, 0x27, 0x27, 0xdd, 0x44, 0x3c, 0xfb, 0xe1, 0xa0, 0x89,
	0xda, 0x45, 0x97, 0xac, 0xd2, 0x10, 0xca, 0xff, 0x2c, 0xf6, 0xa8, 0x25,
	0x6c, 0xd3, 0xa0, 0x95, 0xab, 0x16, 0x6d, 0xb7, 0x0c, 0x71, 0x10, 0x3b,
	0xa1, 0x10, 0xed, 0xf2, 0xdb, 0x17,
}

// EncodeEk writes the Kemeleon encoding of the ML-KEM-1024
// encapsulation key ek into out, using coins. out must be
// EncodedKeyBytes, ek must be EncapsulationKeyBytes, and coins must be
// CoinBytes. coins MUST be uniformly random and kept secret: with known
// coins the encoding is a verifier for the key.
//
// EncodeEk returns ErrInvalidKey if a 12-bit input coefficient is not in
// [0,q). ML-BUA-sKEM KeyGen always passes a canonical ML-KEM key, so its
// encoding cannot fail; the check is a defensive assertion for other
// callers, on the public ek and not on the secret coins.
//
// out is unspecified when EncodeEk returns an error.
func EncodeEk(out, ek, coins []byte) error {
	if len(out) != EncodedKeyBytes || len(ek) != EncapsulationKeyBytes || len(coins) != CoinBytes {
		return ErrSize
	}

	var a [Degree]uint16
	var bad uint32
	for i := 0; i < ParamK; i++ {
		base := 384 * i
		for j := 0; j < Degree/2; j++ {
			b := ek[base+3*j:]
			a[2*j] = uint16(b[0]) | uint16(b[1]&0x0f)<<8
			a[2*j+1] = uint16(b[1])>>4 | uint16(b[2])<<4
			// a - (q-1) is negative, and its uint32 form has the top
			// bit set, exactly when a >= q. OR keeps the work flat.
			bad |= uint32(modulus-1) - uint32(a[2*j])
			bad |= uint32(modulus-1) - uint32(a[2*j+1])
		}
		vectorEncode(out[PolynomialBytes*i:], &a, coins[coinBytesPerPoly*i:])
	}
	// rho is public and passes through unchanged.
	copy(out[PolynomialBytes*ParamK:], ek[384*ParamK:])

	if bad>>31 != 0 {
		return ErrInvalidKey
	}
	return nil
}

// DecodeEk writes the encapsulation key encoded in eek into out. out
// must be EncapsulationKeyBytes and eek must be EncodedKeyBytes. Every
// byte string of the right length decodes to a valid key: coefficients
// are reduced mod q, and the seed passes through.
func DecodeEk(out, eek []byte) error {
	if len(out) != EncapsulationKeyBytes || len(eek) != EncodedKeyBytes {
		return ErrSize
	}

	var a [Degree]uint16
	for i := 0; i < ParamK; i++ {
		vectorDecode(&a, eek[PolynomialBytes*i:])
		base := 384 * i
		for j := 0; j < Degree/2; j++ {
			b := out[base+3*j:]
			b[0] = byte(a[2*j])                  //nolint:gosec // 12-bit coefficient packed into bytes; truncation is the encoding
			b[1] = byte(a[2*j]>>8 | a[2*j+1]<<4) //nolint:gosec // 12-bit coefficient packed into bytes; truncation is the encoding
			b[2] = byte(a[2*j+1] >> 4)           //nolint:gosec // 12-bit coefficient packed into bytes; the high bits fit in a byte
		}
	}
	copy(out[384*ParamK:], eek[PolynomialBytes*ParamK:])
	return nil
}

// mulAdd computes x = x*c + a over nl limbs. nl is public.
func mulAdd(x *[encodedLimbs]uint32, nl int, c, a uint32) {
	t := uint64(a)
	for i := 0; i < nl; i++ {
		t += uint64(x[i]) * uint64(c)
		x[i] = uint32(t) //nolint:gosec // low 32 bits of the accumulator; the carry is shifted out next
		t >>= 32
	}
}

// addMQN computes x += m*q^n over encodedLimbs limbs. m and q^n are
// public in length; the loop bounds do not depend on their values.
func addMQN(x *[encodedLimbs]uint32, m []uint32) {
	for i := range m {
		var carry uint64
		for j := 0; i+j < encodedLimbs; j++ {
			var limb uint64
			if j < qnLimbs {
				limb = uint64(qn[j])
			}
			carry += uint64(m[i])*limb + uint64(x[i+j])
			x[i+j] = uint32(carry) //nolint:gosec // low 32 bits of the accumulator; the carry is shifted out next
			carry >>= 32
		}
	}
}

// divd is Barrett division (HAC 14.42) of y < d*2^16 by d, for d in
// {q, q^2}. It returns floor(y/d) and y mod d without branching: mask is
// all ones when the estimate was one too high.
func divd(y uint64, d uint32, mu uint64) (quo, rem uint32) {
	est := (y * mu) >> 47
	s := uint32(y - est*uint64(d)) //nolint:gosec // s < 2d and d <= q^2 < 2^32
	mask := uint32(0) - (1 ^ ((s - d) >> 31))
	rem = s - (mask & d)
	quo = uint32(est) - mask
	return quo, rem
}

// divQQ divides x by q^2 in place and returns the remainder. Loop
// bounds are public; each step handles 16 bits through divd.
func divQQ(x *[encodedLimbs]uint32, nl int) uint32 {
	const d = modulus * modulus
	const mu = (uint64(1) << 47) / d
	var rem uint32
	for i := nl - 1; i >= 0; i-- {
		hi, r := divd((uint64(rem)<<16)|uint64(x[i]>>16), d, mu)
		lo, r := divd((uint64(r)<<16)|uint64(x[i]&0xffff), d, mu)
		x[i] = hi<<16 | lo
		rem = r
	}
	return rem
}

// vectorEncode writes VectorEncode(a) into out. It is the fixed-width,
// retry-free profile: the padding draw is a uniform reduction over a
// public range, not a rejection loop.
func vectorEncode(out []byte, a *[Degree]uint16, coins []byte) {
	var r, y [encodedLimbs]uint32
	var m [multiplierLimbs]uint32
	var rnd [coinLimbs]uint32
	var p [coinLimbs + multiplierLimbs]uint32

	// r = sum a[i] * q^i, in public-size steps of two coefficients.
	for i := Degree - 2; i >= 0; i -= 2 {
		nl := (12*(Degree-i) + 31) / 32
		mulAdd(&r, nl, modulus*modulus, uint32(a[i+1])*modulus+uint32(a[i]))
	}

	// m = K, the floor of 2^encodedBits / q^n, from the top of KR.
	for i := 0; i < 4*multiplierLimbs; i++ {
		var b uint32
		if keyOffset+i < len(kr) {
			b = uint32(kr[keyOffset+i])
		}
		m[i/4] |= b << (8 * (i % 4))
	}
	y = r
	addMQN(&y, m[:])
	// m += 1 when r + K*q^n < 2^encodedBits, so that the draw below has
	// the full range floor((2^encodedBits - 1 - r)/q^n) + 1. The bit
	// test becomes a mask, not a branch.
	carry := uint64(1 ^ ((y[encodedBits/32] >> (encodedBits % 32)) & 1))
	for j := 0; j < multiplierLimbs; j++ {
		carry += uint64(m[j])
		m[j] = uint32(carry) //nolint:gosec // low 32 bits of the accumulator; the carry is shifted out next
		carry >>= 32
	}

	for i := 0; i < coinBytesPerPoly; i++ {
		rnd[i/4] |= uint32(coins[i]) << (8 * (i % 4))
	}
	// m_draw = floor(rnd * m / 2^(32*coinLimbs)).
	for i := 0; i < multiplierLimbs; i++ {
		var carry uint64
		for j := 0; j < coinLimbs; j++ {
			carry += uint64(rnd[j])*uint64(m[i]) + uint64(p[i+j])
			p[i+j] = uint32(carry) //nolint:gosec // low 32 bits of the accumulator; the carry is shifted out next
			carry >>= 32
		}
		p[i+coinLimbs] = uint32(carry)
	}

	addMQN(&r, p[coinLimbs:])
	for i := 0; i < PolynomialBytes; i++ {
		out[i] = byte(r[i/4] >> (8 * (i % 4))) //nolint:gosec // low byte of the packed limb
	}
}

// vectorDecode reads VectorDecode(in) into a. Every input decodes: each
// coefficient is the next base-q digit, so it is already reduced.
func vectorDecode(a *[Degree]uint16, in []byte) {
	var r [encodedLimbs]uint32
	for i := 0; i < PolynomialBytes; i++ {
		r[i/4] |= uint32(in[i]) << (8 * (i % 4))
	}
	for i := 0; i < Degree; i += 2 {
		nl := (encodedBits - 117*i/10 + 31) / 32
		rem := divQQ(&r, nl)
		hi, lo := divd(uint64(rem), modulus, mulQ)
		a[i+1] = uint16(hi) //nolint:gosec // Barrett hi is < q < 2^16
		a[i] = uint16(lo)   //nolint:gosec // Barrett lo is < q < 2^16
	}
}

// mulQ is the Barrett constant for division by q.
const mulQ = (uint64(1) << 47) / modulus
