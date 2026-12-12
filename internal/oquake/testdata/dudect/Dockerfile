FROM golang:1.27.5-bookworm
WORKDIR /work
COPY . /work
RUN go build -buildmode=c-archive -tags v5 -o /work/liboquake_go.a ./cmd/dudect
