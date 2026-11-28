# Image for one Go service of the workspace (egress, vault, fakeapi).
# Build context: agents/.   docker build --build-arg SERVICE=egress .
FROM golang:1.25-alpine AS build
ARG SERVICE
ENV GOWORK=off CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY shared ./shared
COPY ${SERVICE} ./${SERVICE}
WORKDIR /src/${SERVICE}
RUN go build -trimpath -ldflags="-s -w" -o /service .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /service /service
ENTRYPOINT ["/service"]
