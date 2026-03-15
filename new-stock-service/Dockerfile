FROM golang:1.23-alpine

WORKDIR /app

COPY . .

RUN go mod tidy && go build -o new-stock-service

EXPOSE 8083

CMD ["./new-stock-service"]
