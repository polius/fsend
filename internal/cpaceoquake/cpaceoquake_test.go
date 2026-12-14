package cpaceoquake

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
	"github.com/polius/fsend/internal/oquake"
	"github.com/polius/fsend/internal/pake"
	"github.com/polius/fsend/internal/pqkdf"
)

const testDST = "443e3089985f0f8dddfb20cc5e8618f447bdcfe6dd39abb23911cd784c075120"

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
			CpaceYa    string   `json:"cpace_ya"`
			CpaceYb    string   `json:"cpace_yb"`
			KeygenSeed string   `json:"keygen_seed"`
			KemeleonM  []string `json:"kemeleon_m"`
			OquakeR    string   `json:"oquake_r"`
			EncapsM    string   `json:"encaps_m"`
		} `json:"randomness"`
		Intermediate struct {
			CpaceISK  string `json:"cpace_ISK"`
			CpaceTh   string `json:"cpace_th"`
			OquakeUpk string `json:"oquake_upk"`
			OquakeK   string `json:"oquake_k"`
			OquakeKey string `json:"oquake_key"`
		} `json:"intermediate"`
		Messages struct {
			Msg1 string `json:"msg1"`
			Msg2 string `json:"msg2"`
			Msg3 string `json:"msg3"`
		} `json:"messages"`
		Outputs struct {
			Key string `json:"key"`
			Th  string `json:"th"`
		} `json:"outputs"`
	} `json:"vectors"`
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	return b
}

func loadVector(t *testing.T) vectorFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/cpaceoquake-x25519-mlbuaskem1024.json")
	if err != nil {
		t.Fatalf("read vector: %v", err)
	}
	var v vectorFile
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("parse vector: %v", err)
	}
	if v.Configuration != "cpaceoquake-x25519-mlbuaskem1024" || len(v.Vectors) != 1 {
		t.Fatalf("unexpected configuration %q, %d vectors", v.Configuration, len(v.Vectors))
	}
	return v
}

func TestVectorE4(t *testing.T) {
	v := loadVector(t).Vectors[0]
	dst := DST()
	prs := mustHex(t, v.Inputs.PRS)
	publicContext := mustHex(t, v.Inputs.PublicContext)
	secretContext := mustHex(t, v.Inputs.SecretContext)
	yaScalar := mustHex(t, v.Randomness.CpaceYa)
	ybScalar := mustHex(t, v.Randomness.CpaceYb)
	seed := mustHex(t, v.Randomness.KeygenSeed)
	oquakeR := mustHex(t, v.Randomness.OquakeR)
	encapsM := mustHex(t, v.Randomness.EncapsM)
	wantISK := mustHex(t, v.Intermediate.CpaceISK)
	wantCPaceTh := mustHex(t, v.Intermediate.CpaceTh)
	wantK := mustHex(t, v.Intermediate.OquakeK)
	wantMsg1 := mustHex(t, v.Messages.Msg1)
	wantMsg2 := mustHex(t, v.Messages.Msg2)
	wantMsg3 := mustHex(t, v.Messages.Msg3)
	wantKey := mustHex(t, v.Outputs.Key)
	wantTh := mustHex(t, v.Outputs.Th)

	ms := make([]*big.Int, len(v.Randomness.KemeleonM))
	for i, s := range v.Randomness.KemeleonM {
		ms[i] = new(big.Int)
		if _, ok := ms[i].SetString(s, 10); !ok {
			t.Fatalf("bad kemeleon_m[%d]", i)
		}
	}
	if len(ms) != 4 {
		t.Fatalf("got %d multipliers", len(ms))
	}
	coins := coinsFromM(t, ekFromSeed(t, seed), ms)

	clientState, msg1, err := Init(dst, prs, publicContext, secretContext, bytes.NewReader(yaScalar))
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer clientState.Destroy()
	if !bytes.Equal(msg1, wantMsg1) {
		t.Fatalf("msg1 mismatch\n got %x\nwant %x", msg1, wantMsg1)
	}

	serverRnd := pqkdf.Concat(ybScalar, seed, coins, oquakeR)
	serverState, msg2, err := Respond(dst, prs, publicContext, secretContext, msg1, bytes.NewReader(serverRnd))
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	defer serverState.Destroy()
	if !bytes.Equal(msg2, wantMsg2) {
		t.Fatalf("msg2 mismatch\n got %x\nwant %x", msg2, wantMsg2)
	}
	if !bytes.Equal(serverState.key1, wantISK) {
		t.Fatalf("CPace ISK mismatch\n got %x\nwant %x", serverState.key1, wantISK)
	}

	ya, err := Msg1Share(msg1)
	if err != nil {
		t.Fatalf("Msg1Share: %v", err)
	}
	yb, _, err := Msg2Parts(msg2)
	if err != nil {
		t.Fatalf("Msg2Parts: %v", err)
	}
	th1 := pqkdf.TH(dst, "CPace", publicContext, ya, yb)
	if !bytes.Equal(th1, wantCPaceTh) {
		t.Fatalf("CPace th mismatch\n got %x\nwant %x", th1, wantCPaceTh)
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
	respond := func(dst, prs, publicContext, secretContext, initMsg []byte) ([]byte, []byte, []byte, error) {
		return oquake.RespondWithEncaps(dst, prs, publicContext, secretContext, initMsg, encaps)
	}
	key, msg3, th, err := initiatorFinish(clientState, msg2, respond)
	if err != nil {
		t.Fatalf("InitiatorFinish: %v", err)
	}
	if !bytes.Equal(gotK, wantK) {
		t.Fatalf("OQUAKE k mismatch\n got %x\nwant %x", gotK, wantK)
	}
	if !bytes.Equal(msg3, wantMsg3) {
		t.Fatalf("msg3 mismatch\n got %x\nwant %x", msg3, wantMsg3)
	}
	if !bytes.Equal(key, wantKey) || !bytes.Equal(th, wantTh) {
		t.Fatalf("client key/th mismatch\n key %x\nwant %x\n th %x\nwant %x", key, wantKey, th, wantTh)
	}

	serverKey, serverTh, ok, err := ResponderFinish(serverState, msg3)
	if err != nil {
		t.Fatalf("ResponderFinish: %v", err)
	}
	if !ok {
		t.Fatal("ResponderFinish rejected the published msg3")
	}
	if !bytes.Equal(serverKey, wantKey) || !bytes.Equal(serverTh, wantTh) {
		t.Fatalf("server key/th mismatch\n key %x\nwant %x\n th %x\nwant %x", serverKey, wantKey, serverTh, wantTh)
	}
}

func TestRandomRoundTrip(t *testing.T) {
	dst := DST()
	prs := []byte("password")
	publicContext := []byte("context")
	client, msg1, err := Init(dst, prs, publicContext, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	server, msg2, err := Respond(dst, prs, publicContext, nil, msg1, crand.Reader)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	defer server.Destroy()
	clientKey, msg3, clientTh, err := InitiatorFinish(client, msg2)
	if err != nil {
		t.Fatalf("InitiatorFinish: %v", err)
	}
	serverKey, serverTh, ok, err := ResponderFinish(server, msg3)
	if err != nil {
		t.Fatalf("ResponderFinish: %v", err)
	}
	if !ok {
		t.Fatal("ResponderFinish rejected a valid run")
	}
	if !bytes.Equal(clientKey, serverKey) || !bytes.Equal(clientTh, serverTh) {
		t.Fatal("keys or transcript hashes differ")
	}
}

func TestWrongPasswordAndTamper(t *testing.T) {
	dst := DST()
	prs := []byte("password")
	publicContext := []byte("context")

	client, msg1, err := Init(dst, prs, publicContext, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	server, msg2, err := Respond(dst, []byte("wrong"), publicContext, nil, msg1, crand.Reader)
	if err != nil {
		t.Fatalf("Respond(wrong): %v", err)
	}
	defer server.Destroy()
	_, msg3, _, err := InitiatorFinish(client, msg2)
	if err != nil {
		t.Fatalf("InitiatorFinish: %v", err)
	}
	if key, _, ok, err := ResponderFinish(server, msg3); err != nil {
		t.Fatalf("ResponderFinish(wrong): %v", err)
	} else if ok {
		t.Fatal("ResponderFinish accepted the wrong password")
	} else if key != nil {
		t.Fatal("ResponderFinish returned a key on failure")
	}

	client2, msg1b, err := Init(dst, prs, publicContext, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client2.Destroy()
	server2, msg2b, err := Respond(dst, prs, publicContext, nil, msg1b, crand.Reader)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	defer server2.Destroy()
	_, msg3b, _, err := InitiatorFinish(client2, msg2b)
	if err != nil {
		t.Fatalf("InitiatorFinish: %v", err)
	}
	bad := append([]byte(nil), msg3b...)
	bad[len(bad)-1] ^= 1
	if key, _, ok, err := ResponderFinish(server2, bad); err != nil {
		t.Fatalf("ResponderFinish(tampered): %v", err)
	} else if ok {
		t.Fatal("ResponderFinish accepted a tampered confirmation")
	} else if key != nil {
		t.Fatal("ResponderFinish returned a key on tampered confirmation")
	}
}

func TestSizeErrors(t *testing.T) {
	dst := DST()
	if _, _, err := Init(dst, nil, nil, nil, nil); err == nil {
		t.Fatal("Init accepted nil randomness")
	}
	if _, _, err := Respond(dst, nil, nil, nil, make([]byte, Msg1Size-1), crand.Reader); err != ErrSize {
		t.Fatalf("short msg1: %v", err)
	}
	client, msg1, err := Init(dst, nil, nil, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	if _, _, _, err := InitiatorFinish(client, make([]byte, Msg2Size-1)); err != ErrSize {
		t.Fatalf("short msg2: %v", err)
	}
	server, _, err := Respond(dst, nil, nil, nil, msg1, crand.Reader)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	defer server.Destroy()
	if _, _, _, err := ResponderFinish(server, make([]byte, Msg3Size-1)); err != ErrSize {
		t.Fatalf("short msg3: %v", err)
	}
}

func TestNeutralElement(t *testing.T) {
	dst := DST()
	msg1 := pqkdf.LV(make([]byte, 32))
	rnd := make([]byte, 32+64+mlbuaskem.CoinsSize+64)
	if _, _, err := Respond(dst, []byte("password"), nil, nil, msg1, bytes.NewReader(rnd)); err == nil {
		t.Fatal("Respond accepted the neutral element")
	}
}

func FuzzRespond(f *testing.F) {
	dst := DST()
	f.Add(make([]byte, Msg1Size))
	f.Fuzz(func(t *testing.T, msg1 []byte) {
		if len(msg1) != Msg1Size {
			return
		}
		rnd := make([]byte, 32+64+mlbuaskem.CoinsSize+64)
		_, msg2, err := Respond(dst, []byte("password"), nil, nil, msg1, bytes.NewReader(rnd))
		if err != nil {
			return
		}
		if len(msg2) != Msg2Size {
			t.Fatalf("msg2 size %d", len(msg2))
		}
	})
}

func FuzzInitiatorFinish(f *testing.F) {
	dst := DST()
	f.Add(make([]byte, Msg2Size))
	f.Fuzz(func(t *testing.T, msg2 []byte) {
		if len(msg2) != Msg2Size {
			return
		}
		st, _, err := Init(dst, []byte("password"), nil, nil, bytes.NewReader(make([]byte, 32)))
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer st.Destroy()
		respond := func(dst, prs, publicContext, secretContext, initMsg []byte) ([]byte, []byte, []byte, error) {
			return make([]byte, Msg3Size), make([]byte, 32), make([]byte, 32), nil
		}
		_, _, _, _ = initiatorFinish(st, msg2, respond)
	})
}

func FuzzResponderFinish(f *testing.F) {
	dst := DST()
	f.Add(make([]byte, Msg3Size))
	client, msg1, err := Init(dst, []byte("password"), nil, nil, crand.Reader)
	if err != nil {
		f.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	server, msg2, err := Respond(dst, []byte("password"), nil, nil, msg1, crand.Reader)
	if err != nil {
		f.Fatalf("Respond: %v", err)
	}
	defer server.Destroy()
	_, msg3, _, err := InitiatorFinish(client, msg2)
	if err != nil {
		f.Fatalf("InitiatorFinish: %v", err)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) != Msg3Size {
			return
		}
		if _, _, _, err := ResponderFinish(server, in); err != nil {
			t.Fatalf("ResponderFinish: %v", err)
		}
	})
	_ = msg3
}

func TestDifferentialExtended(t *testing.T) {
	path := os.Getenv("CPACEOQUAKE_DIFFERENTIAL")
	if path == "" {
		t.Skip("set CPACEOQUAKE_DIFFERENTIAL to a corpus file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	lines := 0
	for n, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) != 18 {
			t.Fatalf("line %d: %d fields, want 18", n+1, len(f))
		}
		dst := DST()
		prs := mustHex(t, f[0])
		publicContext := mustHex(t, f[1])
		secretContext := mustHex(t, f[2])
		yaScalar := mustHex(t, f[3])
		ybScalar := mustHex(t, f[4])
		seed := mustHex(t, f[5])
		ms := make([]*big.Int, 4)
		for i := range ms {
			ms[i] = new(big.Int)
			if _, ok := ms[i].SetString(f[6+i], 10); !ok {
				t.Fatalf("line %d: bad multiplier", n+1)
			}
		}
		oquakeR := mustHex(t, f[10])
		encapsM := mustHex(t, f[11])
		wantMsg1 := mustHex(t, f[12])
		wantMsg2 := mustHex(t, f[13])
		wantMsg3 := mustHex(t, f[14])
		wantKey := mustHex(t, f[15])
		wantTh := mustHex(t, f[16])
		wantISK := mustHex(t, f[17])

		coins := coinsFromM(t, ekFromSeed(t, seed), ms)
		client, msg1, err := Init(dst, prs, publicContext, secretContext, bytes.NewReader(yaScalar))
		if err != nil {
			t.Fatalf("line %d: Init: %v", n+1, err)
		}
		if !bytes.Equal(msg1, wantMsg1) {
			t.Fatalf("line %d: msg1 differs", n+1)
		}
		serverRnd := pqkdf.Concat(ybScalar, seed, coins, oquakeR)
		server, msg2, err := Respond(dst, prs, publicContext, secretContext, msg1, bytes.NewReader(serverRnd))
		if err != nil {
			t.Fatalf("line %d: Respond: %v", n+1, err)
		}
		if !bytes.Equal(msg2, wantMsg2) || !bytes.Equal(server.key1, wantISK) {
			t.Fatalf("line %d: msg2 or ISK differs", n+1)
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
		respond := func(dst, prs, publicContext, secretContext, initMsg []byte) ([]byte, []byte, []byte, error) {
			return oquake.RespondWithEncaps(dst, prs, publicContext, secretContext, initMsg, encaps)
		}
		key, msg3, th, err := initiatorFinish(client, msg2, respond)
		if err != nil {
			t.Fatalf("line %d: InitiatorFinish: %v", n+1, err)
		}
		if !bytes.Equal(msg3, wantMsg3) || !bytes.Equal(key, wantKey) || !bytes.Equal(th, wantTh) {
			t.Fatalf("line %d: client output differs", n+1)
		}
		serverKey, serverTh, ok, err := ResponderFinish(server, msg3)
		if err != nil {
			t.Fatalf("line %d: ResponderFinish: %v", n+1, err)
		}
		if !ok || !bytes.Equal(serverKey, wantKey) || !bytes.Equal(serverTh, wantTh) {
			t.Fatalf("line %d: server output differs", n+1)
		}
		client.Destroy()
		server.Destroy()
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

func TestRevisionAndDST(t *testing.T) {
	if Revision != "draft-vos-cfrg-pqpake-04" {
		t.Fatalf("Revision = %q", Revision)
	}
	got := DST()
	if len(got) != 32 {
		t.Fatalf("DST length = %d, want 32", len(got))
	}
	if hex.EncodeToString(got) != testDST {
		t.Fatalf("DST = %x, want %s", got, testDST)
	}
	got[0] ^= 0xff
	if bytes.Equal(got, DST()) {
		t.Fatal("DST returned shared storage")
	}
}

func TestEncodePublicContext(t *testing.T) {
	got := EncodePublicContext([]byte{1, 2}, []byte("u"), []byte("ss"))
	want := []byte{
		0, 0, 0, 2, 1, 2,
		0, 0, 0, 1, 'u',
		0, 0, 0, 2, 's', 's',
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}

func TestMessageCodec(t *testing.T) {
	share := bytes.Repeat([]byte{0x42}, pake.ShareSize)
	msg1, err := Msg1FromShare(share)
	if err != nil {
		t.Fatalf("Msg1FromShare: %v", err)
	}
	if len(msg1) != Msg1Size {
		t.Fatalf("msg1 length = %d, want %d", len(msg1), Msg1Size)
	}
	gotShare, err := Msg1Share(msg1)
	if err != nil || !bytes.Equal(gotShare, share) {
		t.Fatalf("Msg1Share = %x, %v", gotShare, err)
	}
	if _, err := Msg1FromShare(make([]byte, pake.ShareSize-1)); err != ErrSize {
		t.Fatalf("short share: %v", err)
	}
	if _, err := Msg1Share(make([]byte, Msg1Size-1)); err != ErrSize {
		t.Fatalf("short msg1: %v", err)
	}

	oqInit := bytes.Repeat([]byte{0x7e}, oquake.InitMsgSize)
	msg2, err := Msg2FromParts(share, oqInit)
	if err != nil {
		t.Fatalf("Msg2FromParts: %v", err)
	}
	if len(msg2) != Msg2Size {
		t.Fatalf("msg2 length = %d, want %d", len(msg2), Msg2Size)
	}
	gotShare, gotOQ, err := Msg2Parts(msg2)
	if err != nil || !bytes.Equal(gotShare, share) || !bytes.Equal(gotOQ, oqInit) {
		t.Fatalf("Msg2Parts = %x, %x, %v", gotShare, gotOQ, err)
	}
	if _, _, err := Msg2Parts(make([]byte, Msg2Size-1)); err != ErrSize {
		t.Fatalf("short msg2: %v", err)
	}
	if _, err := Msg2FromParts(make([]byte, pake.ShareSize-1), oqInit); err != ErrSize {
		t.Fatalf("short share: %v", err)
	}
}

func TestLvDecodeErrors(t *testing.T) {
	cases := [][]byte{
		nil,
		{0},
		{0, 32},
		{0, 33, 1, 2, 3},
		{0, 32, 1, 2, 3},
	}
	for _, b := range cases {
		if _, _, ok := lvDecode(b); ok {
			t.Fatalf("lvDecode accepted %x", b)
		}
	}
	if v, rest, ok := lvDecode([]byte{0, 2, 7, 8, 9}); !ok || len(v) != 2 || len(rest) != 1 {
		t.Fatalf("valid lvDecode: %x %x %v", v, rest, ok)
	}
}

func TestInitRespondErrors(t *testing.T) {
	dst := DST()
	if _, _, err := Init(dst, nil, nil, nil, nil); err == nil {
		t.Fatal("Init accepted nil randomness")
	}
	if _, _, err := Respond(dst, nil, nil, nil, make([]byte, Msg1Size), nil); err == nil {
		t.Fatal("Respond accepted nil randomness")
	}
	zero := make([]byte, Msg1Size)
	if _, _, err := Respond(dst, nil, nil, nil, zero, crand.Reader); err != ErrSize {
		t.Fatalf("malformed msg1: %v", err)
	}
	shortLen := append([]byte{0, 31}, make([]byte, 32)...)
	if _, _, err := Respond(dst, nil, nil, nil, shortLen, crand.Reader); err != ErrSize {
		t.Fatalf("short Yb length: %v", err)
	}

	client, _, err := Init(dst, []byte("pw"), nil, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	if _, _, _, err := InitiatorFinish(client, make([]byte, Msg2Size)); err != ErrSize {
		t.Fatalf("malformed msg2: %v", err)
	}
	server, _, err := Respond(dst, []byte("pw"), nil, nil, func() []byte {
		m := make([]byte, Msg1Size)
		m[1] = 32
		return m
	}(), crand.Reader)
	if err == nil {
		server.Destroy()
		t.Fatal("Respond accepted an empty Ya")
	}
}

func TestWrongRoleStateErrors(t *testing.T) {
	dst := DST()
	client, msg1, err := Init(dst, []byte("pw"), nil, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	server, _, err := Respond(dst, []byte("pw"), nil, nil, msg1, crand.Reader)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	defer server.Destroy()
	if _, _, _, err := ResponderFinish(client, make([]byte, Msg3Size)); err != ErrSize {
		t.Fatalf("client state in ResponderFinish: %v", err)
	}
	if _, _, _, err := InitiatorFinish(server, make([]byte, Msg2Size)); err != ErrSize {
		t.Fatalf("server state in InitiatorFinish: %v", err)
	}
	client.Destroy()
	client.Destroy()
	server.Destroy()
	server.Destroy()
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestReaderErrors(t *testing.T) {
	dst := DST()
	if _, _, err := Init(dst, nil, nil, nil, errReader{}); err == nil {
		t.Fatal("Init accepted a failing reader")
	}
	if _, _, err := Respond(dst, nil, nil, nil, make([]byte, Msg1Size), errReader{}); err == nil {
		t.Fatal("Respond accepted a failing reader")
	}
}

func TestInitiatorFinishLowOrder(t *testing.T) {
	dst := DST()
	client, _, err := Init(dst, []byte("pw"), nil, nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	msg2 := pqkdf.Concat(pqkdf.LV(make([]byte, 32)), make([]byte, oquake.InitMsgSize))
	if _, _, _, err := InitiatorFinish(client, msg2); err == nil {
		t.Fatal("InitiatorFinish accepted the neutral element")
	}
}

func TestPublicContextBinding(t *testing.T) {
	dst := DST()
	client, msg1, err := Init(dst, []byte("pw"), []byte("ctxA"), nil, crand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer client.Destroy()
	server, msg2, err := Respond(dst, []byte("pw"), []byte("ctxB"), nil, msg1, crand.Reader)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	defer server.Destroy()
	_, msg3, _, err := InitiatorFinish(client, msg2)
	if err != nil {
		t.Fatalf("InitiatorFinish: %v", err)
	}
	if _, _, ok, err := ResponderFinish(server, msg3); err != nil {
		t.Fatalf("ResponderFinish: %v", err)
	} else if ok {
		t.Fatal("different public contexts authenticated")
	}
}
