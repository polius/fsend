#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <valgrind/memcheck.h>
#include "libkemeleon_go.h"

#define EK 1568
#define COINS 144
#define EEK 1596

static uint8_t ek[EK];
static uint8_t coins[COINS];
static uint8_t eek[EEK];
static uint8_t out[EEK];

static uint32_t state = 20261213u;
static uint32_t rnd(void) {
  state ^= state << 13;
  state ^= state >> 17;
  state ^= state << 5;
  return state;
}

int main(int argc, char **argv) {
  for (int j = 0; j < 512; j++) {
    uint32_t c0 = rnd() % 3329, c1 = rnd() % 3329;
    ek[3 * j] = (uint8_t)c0;
    ek[3 * j + 1] = (uint8_t)((c0 >> 8) | (c1 << 4));
    ek[3 * j + 2] = (uint8_t)(c1 >> 4);
  }
  for (int j = 0; j < 32; j++) ek[1536 + j] = (uint8_t)rnd();
  for (int j = 0; j < COINS; j++) coins[j] = (uint8_t)rnd();
  for (int j = 0; j < EEK; j++) eek[j] = (uint8_t)rnd();

  uint8_t one = 1;
  if (argc > 1 && strcmp(argv[1], "noop") == 0) {
    ct_noop();
    return 0;
  }
  if (argc > 1 && strcmp(argv[1], "branch") == 0) {
    VALGRIND_MAKE_MEM_UNDEFINED(&one, 1);
    ct_branch(&one);
    VALGRIND_MAKE_MEM_DEFINED(&one, 1);
    return 0;
  }
  if (argc > 1 && strcmp(argv[1], "index") == 0) {
    VALGRIND_MAKE_MEM_UNDEFINED(&one, 1);
    ct_index(&one);
    VALGRIND_MAKE_MEM_DEFINED(&one, 1);
    return 0;
  }
  if (argc > 1 && strcmp(argv[1], "copy") == 0) {
    VALGRIND_MAKE_MEM_UNDEFINED(coins, COINS);
    ct_copy(coins, COINS);
    VALGRIND_MAKE_MEM_DEFINED(coins, COINS);
    return 0;
  }
  if (argc > 1 && strcmp(argv[1], "decode") == 0) {
    VALGRIND_MAKE_MEM_UNDEFINED(eek, EEK);
    int rc = kemeleon_decode_go(out, eek);
    VALGRIND_MAKE_MEM_DEFINED(out, EEK);
    return rc;
  }
  VALGRIND_MAKE_MEM_UNDEFINED(coins, COINS);
  int rc = kemeleon_encode_go(out, ek, coins);
  VALGRIND_MAKE_MEM_DEFINED(out, EEK);
  return rc;
}
