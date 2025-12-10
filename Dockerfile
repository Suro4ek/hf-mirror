FROM golang:1.24-alpine AS builder

WORKDIR /app

COPY go.mod ./
COPY main.go ./

RUN go build -o hf-mirror .

FROM alpine:3.19

RUN apk --no-cache add ca-certificates

WORKDIR /app

COPY --from=builder /app/hf-mirror .

ENV PORT=8080
ENV HOST=0.0.0.0

EXPOSE 8080

CMD ["./hf-mirror"]
