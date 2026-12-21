# syntax=docker/dockerfile:1
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/seko2api .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/seko2api /seko2api
EXPOSE 8790
ENTRYPOINT ["/seko2api", "-config", "/config/config.json"]
