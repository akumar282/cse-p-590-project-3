FROM golang:1.23-alpine
WORKDIR /app
COPY . .
RUN go mod tidy && go build -o order-placer-service
EXPOSE 8083
CMD ["./order-placer-service"]
