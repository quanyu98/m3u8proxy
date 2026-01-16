# Build stage
FROM hub.122351.xyz/golang:alpine AS builder

WORKDIR /app

# Copy go mod file
COPY go.mod ./
# COPY go.sum ./ # Uncomment if you have go.sum

# Download dependencies
RUN go mod download

# Copy source code
COPY . .

# Build the application
# CGO_ENABLED=0 for static compilation, essential for Alpine compatibility
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o m3u8proxy .

# Final stage
# Using jrottenberg/ffmpeg:4.4-alpine as requested
FROM hub.122351.xyz/jrottenberg/ffmpeg:8.0-alpine

# Reset entrypoint because the base image sets it to run ffmpeg
ENTRYPOINT []

WORKDIR /app

# Copy binary from builder
COPY --from=builder /app/m3u8proxy .

# Copy static assets if any (e.g. routes.json if you want to include a default one)
# COPY routes.json .

# Set environment variables with defaults
ENV AUTH_USER=admin
ENV AUTH_PASS=password
ENV ROUTES_PATH=/cfg/routes.json
ENV TEMP_DIR=/dev/shm/m3u8proxy
ENV FFMPEG_VCODEC=auto
ENV FFMPEG_PRESET=ultrafast
ENV FFMPEG_ACODEC=auto

# HTTPS certificates directory
# Mount volume to /cfg/cert to enable HTTPS
# Expects cert.pem and key.pem inside
RUN mkdir -p /cfg/cert

# Expose the port
EXPOSE 8080
EXPOSE 6060

# Run the application
CMD ["./m3u8proxy"]
