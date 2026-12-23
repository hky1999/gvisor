// Copyright 2026 The gVisor Authors.
// SPDX-License-Identifier: Apache-2.0

#define _GNU_SOURCE
#include <assert.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>
#define MB (1UL << 20)
static unsigned char block[MB];
static unsigned char *ram;
static size_t rmb, fmb;
static int fd;
static unsigned char pat(size_t i, int file) {
  return 1 + (i * 17 + file * 97) % 251;
}
static void verify(size_t mb, int file, size_t len) {
  unsigned char *p = file ? block : ram + mb * MB;
  if (file) {
    assert(pread(fd, block, len, mb * MB) == len);
    p = block;
  }
  for (size_t j = 0; j < len; j++) assert(p[j] == pat(mb, file));
}
static void check(int seed) {
  if (!seed) return;
  assert(pread(fd, block, MB / 2, 15 * MB) == MB / 2);
  for (size_t j = 0; j < MB / 2; j++) {
    assert(ram[15 * MB + j] == seed);
    assert(block[j] == 255 - seed);
  }
}
int main(int argc, char **argv) {
  assert(argc == 3);
  rmb = atoll(argv[1]);
  fmb = atoll(argv[2]);
  assert(rmb >= 32 && fmb >= 32);
  ram = mmap(0, rmb * MB, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS,
             -1, 0);
  assert(ram != MAP_FAILED);
  fd = open("/value", O_CREAT | O_TRUNC | O_RDWR, 0600);
  assert(fd >= 0);
  for (size_t i = 0; i < fmb; i++) {
    memset(block, pat(i, 1), MB);
    assert(write(fd, block, MB) == MB);
  }
  assert(!fsync(fd));
  for (size_t i = 0; i < rmb; i++) memset(ram + i * MB, pat(i, 0), MB);
  close(creat("/ready", 0600));
  int seed = 0;
  for (;;) {
    FILE *f = fopen("/ask", "r");
    if (!f) {
      usleep(20000);
      continue;
    }
    int x;
    assert(fscanf(f, "%d", &x) == 1);
    fclose(f);
    unlink("/ask");
    if (x == 0) {
      for (int j = 3; j < 8; j++) {
        verify(j, 0, MB);
        verify(j, 1, MB);
      }
    }
    if (x >= 1) {
      assert(x < 240);
      check(seed);
      seed = x;
      memset(ram + 15 * MB, seed, MB / 2);
      memset(block, 255 - seed, MB / 2);
      assert(pwrite(fd, block, MB / 2, 15 * MB) == MB / 2);
      assert(!fsync(fd));
    }
    if (x == -2) {
      verify(rmb - 1, 0, MB);
      verify(fmb - 1, 1, MB);
    }
    if (x == -3) {
      for (int i = 0; i < rmb; i++)
        if (i != 15) verify(i, 0, MB);
      for (int i = 0; i < fmb; i++)
        if (i != 15) verify(i, 1, MB);
      assert(pread(fd, block, MB / 2, 15 * MB + MB / 2) == MB / 2);
      for (size_t j = 0; j < MB / 2; j++) {
        assert(ram[15 * MB + MB / 2 + j] == pat(15, 0));
        assert(block[j] == pat(15, 1));
      }
    }
    check(seed);
    FILE *out = fopen("/result.tmp", "w");
    assert(out);
    fprintf(out, "%d %d\n", x, seed);
    fclose(out);
    assert(!rename("/result.tmp", "/result"));
  }
}
