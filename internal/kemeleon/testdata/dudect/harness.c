#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#define DUDECT_IMPLEMENTATION
#include "dudect.h"
#include "libkemeleon_go.h"

#define EK 1568
#define COINS 144
#define EEK 1596

#ifndef NUM_MEASUREMENTS
#define NUM_MEASUREMENTS 20000
#endif

static uint8_t ek[EK];
static uint8_t coins_a[COINS];
static uint8_t coins_b[COINS];
static uint8_t eek_a[EEK];
static uint8_t eek_b[EEK];
static uint8_t out[EEK];

/* Deterministic seed; only feeds the harness, never the encoder. */
static uint32_t rng_state = 20261212u;
static uint32_t rnd(void) {
  rng_state ^= rng_state << 13;
  rng_state ^= rng_state >> 17;
  rng_state ^= rng_state << 5;
  return rng_state;
}

static void init_inputs(void) {
  for (int j = 0; j < 512; j++) {
    uint32_t c0 = rnd() % 3329, c1 = rnd() % 3329;
    ek[3 * j] = (uint8_t)c0;
    ek[3 * j + 1] = (uint8_t)((c0 >> 8) | (c1 << 4));
    ek[3 * j + 2] = (uint8_t)(c1 >> 4);
  }
  for (int j = 0; j < 32; j++) ek[1536 + j] = (uint8_t)rnd();
  for (int j = 0; j < COINS; j++) {
    coins_a[j] = (uint8_t)rnd();
    coins_b[j] = (uint8_t)rnd();
  }
  /* Every 1596-byte string is a valid encoding, so random bytes are fine. */
  for (int j = 0; j < EEK; j++) {
    eek_a[j] = (uint8_t)rnd();
    eek_b[j] = (uint8_t)rnd();
  }
}

/* Selects a or b bytewise without letting the compiler turn the class
 * bit into a choice of address: both inputs are read every time, and
 * the result always lands in the same stack buffer. */
static void select_bytes(uint8_t *dst, const uint8_t *a, const uint8_t *b,
                         size_t n, uint8_t bit) {
  uint8_t mask = (uint8_t)(0 - (bit & 1));
  volatile const uint8_t *va = a, *vb = b;
  for (size_t j = 0; j < n; j++)
    dst[j] = (va[j] & (uint8_t)~mask) | (vb[j] & mask);
}

#ifdef LEAKY_CONTROL
/* Negative control: work grows with the class byte. */
uint8_t do_one_computation(uint8_t *data) {
  volatile uint8_t sink = 0;
  int n = 1 + (*data & 1) * 2000;
  for (int i = 0; i < n; i++) sink ^= (uint8_t)i;
  return sink;
}
#elif defined(DECODE_HARNESS)
uint8_t do_one_computation(uint8_t *data) {
  uint8_t encoded[EEK];
  select_bytes(encoded, eek_a, eek_b, EEK, *data);
  /* Decode is ~4x slower than encode, so one call per measurement. */
  return (uint8_t)kemeleon_decode_go(out, encoded);
}
#else
uint8_t do_one_computation(uint8_t *data) {
  uint8_t secret[COINS];
  select_bytes(secret, coins_a, coins_b, COINS, *data);
  int rc = 0;
  for (int i = 0; i < 4; i++)
    rc |= kemeleon_encode_go(out, ek, secret);
  return (uint8_t)rc;
}
#endif

void prepare_inputs(dudect_config_t *c, uint8_t *input_data, uint8_t *classes) {
  for (size_t i = 0; i < c->number_measurements; i++) {
    classes[i] = randombit();
    input_data[i * c->chunk_size] = classes[i];
  }
}

int main(void) {
  setvbuf(stdout, NULL, _IONBF, 0);
  init_inputs();
#ifdef PLACEBO
  /* Both classes run on identical data: any verdict is environmental bias. */
  memcpy(coins_b, coins_a, COINS);
  memcpy(eek_b, eek_a, EEK);
#endif
  dudect_config_t config = {.chunk_size = 1,
                            .number_measurements = NUM_MEASUREMENTS};
  dudect_ctx_t ctx;
  dudect_init(&ctx, &config);
  dudect_state_t state = DUDECT_NO_LEAKAGE_EVIDENCE_YET;
  int rounds = 0;
  int timed_out = 0;
#ifdef TIME_LIMIT_SECONDS
  struct timespec started, now;
  clock_gettime(CLOCK_MONOTONIC, &started);
#endif
  while (state == DUDECT_NO_LEAKAGE_EVIDENCE_YET && rounds++ < 400) {
    state = dudect_main(&ctx);
#ifdef TIME_LIMIT_SECONDS
    clock_gettime(CLOCK_MONOTONIC, &now);
    if (now.tv_sec - started.tv_sec >= TIME_LIMIT_SECONDS) {
      timed_out = 1;
      break;
    }
#endif
  }
  dudect_free(&ctx);
  printf("final state: %s after %d batches%s\n",
         state == DUDECT_LEAKAGE_FOUND ? "LEAKAGE_FOUND"
                                       : "NO_LEAKAGE_EVIDENCE_YET",
         rounds, timed_out ? " (time limit)" : "");
  return state == DUDECT_LEAKAGE_FOUND ? 1 : 0;
}
