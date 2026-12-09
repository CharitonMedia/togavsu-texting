# Texting module image.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/texting ./cmd/texting

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/texting /texting
EXPOSE 8080
ENTRYPOINT ["/texting", "serve"]
