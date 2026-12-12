FROM golang:1.27.5-bookworm
RUN apt-get update \
 && apt-get install -y --no-install-recommends valgrind libc6-dbg \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /work
COPY . /work
RUN go build -buildmode=c-archive -tags kemeleon -o /work/libkemeleon_go.a ./cmd/ctgrind
RUN cc -O2 -g -o /work/ctgrind harness_ct.c /work/libkemeleon_go.a
