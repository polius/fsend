#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#define DUDECT_IMPLEMENTATION
#include "dudect.h"
#include "liboquake_go.h"

#ifndef NUM_MEASUREMENTS
#define NUM_MEASUREMENTS 20000
#endif

#ifndef PAIR
#define PAIR 0
#endif

#ifdef LEAKY_CONTROL
uint8_t do_one_computation(uint8_t *data) {
  volatile uint8_t sink = 0;
  int n = 1 + (*data & 1) * 2000;
  for (int i = 0; i < n; i++) sink ^= (uint8_t)i;
  return sink;
}
#elif defined(EXPAND)
uint8_t do_one_computation(uint8_t *data) {
  return (uint8_t)oquake_expand_go(PAIR, *data & 1);
}
#elif defined(DECAPS)
uint8_t do_one_computation(uint8_t *data) {
  return (uint8_t)oquake_decaps_go(PAIR, *data & 1);
}
#elif defined(PLACEBO)
uint8_t do_one_computation(uint8_t *data) {
  (void)data;
  return (uint8_t)oquake_finish_go(PAIR, 0);
}
#else
uint8_t do_one_computation(uint8_t *data) {
  return (uint8_t)oquake_finish_go(PAIR, *data & 1);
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
  if (oquake_setup() != 0) {
    fprintf(stderr, "oquake_setup failed\n");
    return 2;
  }
  /* Warm both paths and the Go heap/GC outside the measurements. */
  for (int i = 0; i < 2000; i++) {
#if defined(DECAPS)
    (void)oquake_decaps_go(PAIR, i & 1);
#elif defined(EXPAND)
    (void)oquake_expand_go(PAIR, i & 1);
#else
    (void)oquake_finish_go(PAIR, i & 1);
#endif
  }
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
  report(&ctx);
  dudect_free(&ctx);
  printf("final state: %s after %d batches%s\n",
         state == DUDECT_LEAKAGE_FOUND ? "LEAKAGE_FOUND"
                                       : "NO_LEAKAGE_EVIDENCE_YET",
         rounds, timed_out ? " (time limit)" : "");
  return state == DUDECT_LEAKAGE_FOUND ? 1 : 0;
}
