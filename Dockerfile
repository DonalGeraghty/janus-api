FROM golang:1.26.5-bookworm AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY *.go ai_catalog.json finance_agent.json index.json meal_analysis.json ./
COPY core/habit_icons.json ./core/habit_icons.json
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/janus .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/janus /janus
ENV JANUS_ENV=production PORT=8080
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 CMD ["/janus", "healthcheck"]
ENTRYPOINT ["/janus"]
