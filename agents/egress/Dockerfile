# Egress proxy image. Build context: agents/ (needs ../shared).
FROM golang:1.25-alpine AS build
ENV GOWORK=off CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY shared ./shared
COPY egress ./egress
WORKDIR /src/egress
RUN go build -trimpath -ldflags="-s -w" -o /egress .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /egress /egress
EXPOSE 8300
ENTRYPOINT ["/egress"]
