FROM golang:1.25-alpine

WORKDIR /app

COPY . .

RUN go mod tidy && go build -o order-email-service

EXPOSE 8085

CMD ["./order-email-service"]
