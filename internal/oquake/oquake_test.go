//go:build v5

package oquake

import (
	"bytes"
	"crypto/mlkem"
	"crypto/mlkem/mlkemtest"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/polius/fsend/internal/kemeleon"
	"github.com/polius/fsend/internal/mlbuaskem"
)

type vectorFile struct {
	Configuration string `json:"configuration"`
	Vectors       []struct {
		Name   string `json:"name"`
		Inputs struct {
			PRS           string `json:"PRS"`
			Sid           string `json:"sid"`
			U             string `json:"U"`
			S             string `json:"S"`
			PublicContext string `json:"public_context"`
			SecretContext string `json:"secret_context"`
		} `json:"inputs"`
		Randomness struct {
			KeygenSeed string   `json:"keygen_seed"`
			KemeleonM  []string `json:"kemeleon_m"`
			OquakeR    string   `json:"oquake_r"`
			EncapsM    string   `json:"encaps_m"`
		} `json:"randomness"`
		Intermediate struct {
			OquakeUpk string `json:"oquake_upk"`
			OquakeK   string `json:"oquake_k"`
		} `json:"intermediate"`
		Messages struct {
			InitMsg string `json:"init_msg"`
			RespMsg string `json:"resp_msg"`
		} `json:"messages"`
		Outputs struct {
			Key string `json:"key"`
			Th  string `json:"th"`
		} `json:"outputs"`
	} `json:"vectors"`
}

const testDST = "601ed384c5775ddd3021f51a4660fff24bf4eaa7845a958b2cade75289d184cd"

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	return b
}

func mustHexF(f *testing.F, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		f.Fatalf("bad fixture: %v", err)
	}
	return b
}

func loadVector(t *testing.T) vectorFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/oquake-mlbuaskem1024.json")
	if err != nil {
		t.Fatalf("read vector: %v", err)
	}
	var v vectorFile
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("parse vector: %v", err)
	}
	if v.Configuration != "oquake-mlbuaskem1024" || len(v.Vectors) != 1 {
		t.Fatalf("unexpected configuration %q, %d vectors", v.Configuration, len(v.Vectors))
	}
	return v
}

func TestVectorE2(t *testing.T) {
	v := loadVector(t).Vectors[0]
	dst := mustHex(t, testDST)
	prs := mustHex(t, v.Inputs.PRS)
	publicContext := mustHex(t, v.Inputs.PublicContext)
	secretContext := mustHex(t, v.Inputs.SecretContext)
	seed := mustHex(t, v.Randomness.KeygenSeed)
	r := mustHex(t, v.Randomness.OquakeR)
	encapsM := mustHex(t, v.Randomness.EncapsM)
	upk := mustHex(t, v.Intermediate.OquakeUpk)
	wantInit := mustHex(t, v.Messages.InitMsg)
	wantResp := mustHex(t, v.Messages.RespMsg)
	wantKey := mustHex(t, v.Outputs.Key)
	wantTh := mustHex(t, v.Outputs.Th)
	wantK := mustHex(t, v.Intermediate.OquakeK)

	if len(wantInit) != InitMsgSize || len(wantResp) != RespMsgSize {
		t.Fatalf("message sizes %d/%d", len(wantInit), len(wantResp))
	}
	kp := &mlbuaskem.KeyPair{SK: seed, Upk: upk}
	st, gotInit, err := initWith(dst, prs, publicContext, secretContext, r, kp)
	if err != nil {
		t.Fatalf("initWith: %v", err)
	}
	defer st.Destroy()
	if !bytes.Equal(gotInit, wantInit) {
		t.Fatalf("init message mismatch\n got %x\nwant %x", gotInit, wantInit)
	}

	var gotK []byte
	encaps := func(pk []byte) ([]byte, []byte, error) {
		ekBytes := make([]byte, kemeleon.EncapsulationKeyBytes)
		if err := kemeleon.DecodeEk(ekBytes, pk); err != nil {
			return nil, nil, err
		}
		ek, err := mlkem.NewEncapsulationKey1024(ekBytes)
		if err != nil {
			return nil, nil, err
		}
		k, ct, err := mlkemtest.Encapsulate1024(ek, encapsM)
		if err != nil {
			return nil, nil, err
		}
		gotK = k
		return k, ct, err
	}
	gotResp, gotKey, gotTh, err := RespondWithEncaps(dst, prs, publicContext, secretContext, gotInit, encaps)
	if err != nil {
		t.Fatalf("respond: %v", err)
	}
	if !bytes.Equal(gotK, wantK) {
		t.Fatalf("encapsulated key mismatch\n got %x\nwant %x", gotK, wantK)
	}
	if !bytes.Equal(gotResp, wantResp) {
		t.Fatalf("resp message mismatch\n got %x\nwant %x", gotResp, wantResp)
	}
	if !bytes.Equal(gotKey, wantKey) {
		t.Fatalf("responder key mismatch\n got %x\nwant %x", gotKey, wantKey)
	}
	if !bytes.Equal(gotTh, wantTh) {
		t.Fatalf("responder th mismatch\n got %x\nwant %x", gotTh, wantTh)
	}

	finKey, finTh, ok, err := Finish(st, gotResp)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !ok {
		t.Fatal("Finish rejected the published response")
	}
	if !bytes.Equal(finKey, wantKey) || !bytes.Equal(finTh, wantTh) {
		t.Fatal("Finish key or transcript hash mismatch")
	}
}

func TestRandomRoundTrip(t *testing.T) {
	dst := mustHex(t, testDST)
	prs := []byte("password")
	publicContext := []byte("context")
	st, initMsg, err := Init(dst, prs, publicContext, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer st.Destroy()
	if len(initMsg) != InitMsgSize {
		t.Fatalf("init message size %d", len(initMsg))
	}
	respMsg, respKey, respTh, err := Respond(dst, prs, publicContext, nil, initMsg)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if len(respMsg) != RespMsgSize {
		t.Fatalf("resp message size %d", len(respMsg))
	}
	key, th, ok, err := Finish(st, respMsg)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !ok {
		t.Fatal("Finish rejected a valid response")
	}
	if !bytes.Equal(key, respKey) || !bytes.Equal(th, respTh) {
		t.Fatal("session keys or transcript hashes differ")
	}
}

func TestWrongPasswordAndTamper(t *testing.T) {
	dst := mustHex(t, testDST)
	prs := []byte("password")
	publicContext := []byte("context")
	st, initMsg, err := Init(dst, prs, publicContext, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer st.Destroy()

	wrongResp, wrongKey, _, err := Respond(dst, []byte("wrong"), publicContext, nil, initMsg)
	if err != nil {
		t.Fatalf("Respond(wrong): %v", err)
	}
	key, _, ok, err := Finish(st, wrongResp)
	if err != nil {
		t.Fatalf("Finish(wrong): %v", err)
	}
	if ok {
		t.Fatal("Finish accepted the wrong password")
	}
	if bytes.Equal(key, wrongKey) {
		t.Fatal("failure returned the responder's key")
	}

	validResp, validKey, _, err := Respond(dst, prs, publicContext, nil, initMsg)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	bad := append([]byte(nil), validResp...)
	bad[len(bad)-1] ^= 1
	key, _, ok, err = Finish(st, bad)
	if err != nil {
		t.Fatalf("Finish(tampered): %v", err)
	}
	if ok {
		t.Fatal("Finish accepted a tampered confirmation")
	}
	if bytes.Equal(key, validKey) {
		t.Fatal("tampered response returned the valid key")
	}
}

func TestSizeErrors(t *testing.T) {
	dst := mustHex(t, testDST)
	if _, _, _, err := Respond(dst, nil, nil, nil, make([]byte, InitMsgSize-1)); err != ErrSize {
		t.Fatalf("short init message: %v", err)
	}
	st, _, err := Init(dst, nil, nil, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer st.Destroy()
	if _, _, _, err := Finish(st, make([]byte, RespMsgSize-1)); err != ErrSize {
		t.Fatalf("short resp message: %v", err)
	}
	if _, _, _, err := Finish(nil, make([]byte, RespMsgSize)); err != ErrSize {
		t.Fatalf("nil state: %v", err)
	}
}

func FuzzRespond(f *testing.F) {
	dst := mustHexF(f, testDST)
	f.Add(make([]byte, InitMsgSize))
	f.Fuzz(func(t *testing.T, initMsg []byte) {
		if len(initMsg) != InitMsgSize {
			return
		}
		resp, _, _, err := Respond(dst, []byte("password"), nil, nil, initMsg)
		if err != nil {
			t.Fatalf("Respond: %v", err)
		}
		if len(resp) != RespMsgSize {
			t.Fatalf("resp size %d", len(resp))
		}
	})
}

func FuzzFinish(f *testing.F) {
	dst := mustHexF(f, testDST)
	f.Add(make([]byte, RespMsgSize))
	st, _, err := Init(dst, []byte("password"), nil, nil, crand.Reader)
	if err != nil {
		f.Fatalf("Init: %v", err)
	}
	defer st.Destroy()
	f.Fuzz(func(t *testing.T, respMsg []byte) {
		if len(respMsg) != RespMsgSize {
			return
		}
		key, _, _, err := Finish(st, respMsg)
		if err != nil {
			t.Fatalf("Finish: %v", err)
		}
		if len(key) != Nkey {
			t.Fatalf("key size %d", len(key))
		}
	})
}

// TestDifferentialExtended runs a corpus generated by the draft authors'
// Python PoC: 15 fields per line (PRS, public_context, secret_context,
// keygen_seed, four decimal Kemeleon multipliers, oquake_r, encaps_m,
// upk, init_msg, resp_msg, key, th). It is skipped unless
// OQUAKE_DIFFERENTIAL names a corpus file.
func TestDifferentialExtended(t *testing.T) {
	path := os.Getenv("OQUAKE_DIFFERENTIAL")
	if path == "" {
		t.Skip("set OQUAKE_DIFFERENTIAL to a corpus file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	lines := 0
	for n, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) != 15 {
			t.Fatalf("line %d: %d fields, want 15", n+1, len(f))
		}
		prs := mustHex(t, f[0])
		publicContext := mustHex(t, f[1])
		secretContext := mustHex(t, f[2])
		seed := mustHex(t, f[3])
		ms := make([]*big.Int, 4)
		for i := range ms {
			ms[i] = new(big.Int)
			if _, ok := ms[i].SetString(f[4+i], 10); !ok {
				t.Fatalf("line %d: bad multiplier", n+1)
			}
		}
		r := mustHex(t, f[8])
		encapsM := mustHex(t, f[9])
		wantUpk := mustHex(t, f[10])
		wantInit := mustHex(t, f[11])
		wantResp := mustHex(t, f[12])
		wantKey := mustHex(t, f[13])
		wantTh := mustHex(t, f[14])

		kp, err := mlbuaskem.NewKey(seed, coinsFromM(t, ekFromSeed(t, seed), ms))
		if err != nil {
			t.Fatalf("line %d: NewKey: %v", n+1, err)
		}
		if !bytes.Equal(kp.Upk, wantUpk) {
			t.Fatalf("line %d: upk differs", n+1)
		}
		st, gotInit, err := initWith(mustHex(t, testDST), prs, publicContext, secretContext, r, kp)
		if err != nil {
			t.Fatalf("line %d: initWith: %v", n+1, err)
		}
		if !bytes.Equal(gotInit, wantInit) {
			t.Fatalf("line %d: init message differs", n+1)
		}
		encaps := func(pk []byte) ([]byte, []byte, error) {
			ekBytes := make([]byte, kemeleon.EncapsulationKeyBytes)
			if err := kemeleon.DecodeEk(ekBytes, pk); err != nil {
				return nil, nil, err
			}
			ek, err := mlkem.NewEncapsulationKey1024(ekBytes)
			if err != nil {
				return nil, nil, err
			}
			return mlkemtest.Encapsulate1024(ek, encapsM)
		}
		gotResp, gotKey, gotTh, err := respond(mustHex(t, testDST), prs, publicContext, secretContext, gotInit, encaps)
		if err != nil {
			t.Fatalf("line %d: respond: %v", n+1, err)
		}
		if !bytes.Equal(gotResp, wantResp) || !bytes.Equal(gotKey, wantKey) || !bytes.Equal(gotTh, wantTh) {
			t.Fatalf("line %d: responder output differs", n+1)
		}
		finKey, finTh, ok, err := Finish(st, gotResp)
		if err != nil {
			t.Fatalf("line %d: Finish: %v", n+1, err)
		}
		if !ok || !bytes.Equal(finKey, wantKey) || !bytes.Equal(finTh, wantTh) {
			t.Fatalf("line %d: initiator output differs", n+1)
		}
		st.Destroy()
		lines++
	}
	if lines < 8 {
		t.Fatalf("corpus has %d lines, want at least 8", lines)
	}
}

func coefficient(ek []byte, poly, i int) uint16 {
	b := ek[384*poly+3*(i/2):]
	if i%2 == 0 {
		return uint16(b[0]) | uint16(b[1]&0x0f)<<8
	}
	return uint16(b[1])>>4 | uint16(b[2])<<4
}

func ekFromSeed(t *testing.T, seed []byte) []byte {
	t.Helper()
	dk, err := mlkem.NewDecapsulationKey1024(seed)
	if err != nil {
		t.Fatalf("NewDecapsulationKey1024: %v", err)
	}
	return dk.EncapsulationKey().Bytes()
}

func coinsFromM(t *testing.T, ek []byte, ms []*big.Int) []byte {
	t.Helper()
	q := big.NewInt(3329)
	qn := new(big.Int).Exp(q, big.NewInt(256), nil)
	limit := new(big.Int).Lsh(big.NewInt(1), 3128)
	limit.Sub(limit, big.NewInt(1))
	coins := make([]byte, 0, mlbuaskem.CoinsSize)
	for poly, m := range ms {
		a := new(big.Int)
		for i := 255; i >= 0; i-- {
			a.Mul(a, q)
			a.Add(a, big.NewInt(int64(coefficient(ek, poly, i))))
		}
		maxM := new(big.Int).Sub(limit, a)
		maxM.Div(maxM, qn)
		if m.Cmp(maxM) > 0 {
			t.Fatalf("polynomial %d: m exceeds MaxM", poly)
		}
		denom := new(big.Int).Add(maxM, big.NewInt(1))
		num := new(big.Int).Lsh(m, 288)
		num.Add(num, new(big.Int).Sub(denom, big.NewInt(1)))
		r := num.Div(num, denom)
		check := new(big.Int).Mul(r, denom)
		check.Rsh(check, 288)
		if check.Cmp(m) != 0 {
			t.Fatalf("polynomial %d: coin inversion failed", poly)
		}
		buf := make([]byte, 36)
		rb := r.Bytes()
		for i := 0; i < len(rb); i++ {
			buf[i] = rb[len(rb)-1-i]
		}
		coins = append(coins, buf...)
	}
	return coins
}

func TestInitAndFinishErrors(t *testing.T) {
	dst := mustHex(t, testDST)
	if _, _, err := Init(dst, nil, nil, nil, nil); err == nil {
		t.Fatal("Init accepted nil randomness")
	}
	kp := &mlbuaskem.KeyPair{SK: make([]byte, mlbuaskem.SeedSize-1)}
	if _, _, err := initWith(dst, nil, nil, nil, make([]byte, Nr), kp); err != ErrSize {
		t.Fatalf("initWith invalid key: %v", err)
	}
	if _, _, err := initWith(dst, nil, nil, nil, make([]byte, Nr-1), kp); err != ErrSize {
		t.Fatalf("initWith short r: %v", err)
	}
	if _, _, ok, err := Finish(&State{}, make([]byte, RespMsgSize)); err != ErrSize || ok {
		t.Fatalf("Finish on zero state: ok=%v err=%v", ok, err)
	}
}

func TestInitReaderError(t *testing.T) {
	dst := mustHex(t, testDST)
	if _, _, err := Init(dst, nil, nil, nil, errReader{}); err == nil {
		t.Fatal("Init accepted a failing reader")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
