FROM golang:1.25-alpine

WORKDIR /app

COPY . .

RUN go mod tidy && go build -o order-queue-service

EXPOSE 8082

CMD ["./order-queue-service"]
