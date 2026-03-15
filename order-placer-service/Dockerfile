FROM golang:1.25-alpine
WORKDIR /app
COPY . .
RUN go mod tidy && go build -o order-placer-service
EXPOSE 8084
CMD ["./order-placer-service"]
