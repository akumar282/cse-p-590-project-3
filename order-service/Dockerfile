FROM golang:1.25-alpine

WORKDIR /app

COPY . .

RUN go mod tidy && go build -o order-service

EXPOSE 8081

CMD ["./order-service"]
