# This is a production multi stage Dockerfile to produce a `distroless` docker image for our production k8s.
# If you wanna try this Dockerfile in your local environment for testing purpose then you can run as follows:
#
# docker build -t metrics-sidecar .
#
# To run the above docker container for testing, you can run following command from your terminal:
#
# docker run -ti --network host metrics-sidecar
#
# On the above `--network host`, we are trying to use host machine's network so that we can use database connectivity
# through `localhost`.
#
# Reference: https://github.com/GoogleContainerTools/distroless/blob/main/base/README.md

FROM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder

COPY go.mod /go/metrics-sidecar/
COPY go.sum /go/metrics-sidecar/
COPY *.go /go/metrics-sidecar/

WORKDIR /go/metrics-sidecar/

RUN go test -race ./... && go vet ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/metrics-sidecar .

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

LABEL maintainer="Zhang Debo <zhang_debo@c.tre-inc.com>"

COPY --from=builder /go/metrics-sidecar/bin/metrics-sidecar /metrics-sidecar

USER 65532:65532

EXPOSE 9999

CMD ["/metrics-sidecar"]
