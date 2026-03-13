# Project 3 Web API


## Running Locally 

### Install Dependencies:

1. `Docker`: make sure you have docker installed on your system, an easy way to do this is through [docker desktop](https://www.docker.com/products/docker-desktop/) which is free to download and use
2. `go`:  used to build and run the project (if the binary isn't readily available for your system), you can download it [here](https://go.dev/doc/install)

### Bring Up or Down the App Stack
The app stack (dependencies along with containerized services) can be brought up and interacted with using docker compose: `docker compose up`

When done you can stop the containers manually in docker desktop or via `docker compose down`. <span style="color:red">**WARNING this will remove the containers and any associated data with them (including DB data)**</span>.

To <span style="color:orange">**STOP**</span> a container you can do so through the docker desktop UI or via compose with `docker compose stop <container name>`.

To bring up or down a *specific* part of the app stack you can specify it in the compose command. For example `docker compose up redis` or `docker compose down my-app`.

### Logging
To do logging aggregation we use a fluentbit sidecar, this tails service logs and can be used to centralize the collected logs for analysis. 

_Note: at the moment this aggregates to standard out but in a prod env would send it to a service to handle ingestion to a time series DB_

#### How to onboard a service to logging
In the `compose.yaml` where you specify your service make sure to:
1. Add your service name to the `depends_on` node for the fluentbit container
2. Add a `service_logs:/logs` entry in your service's `volumes` node

_See `compose.yaml` --> `example-service` for an example of onboarding_

This will ensure that logs your service outputs to a `/logs/.log` file get picked up and aggregated by fluentbit. 

### Metrics
To do metrics aggregation we will use prometheus. The way pormetheus works is for services that register with it it will scrape the `/metrics` port that has been registered. From there metrics can be queried and analyzed on the prometheus host (in our case `localhost:9090`).

_Note: when looking for metric names to check in prometheus you can go to your service's host:port (`localhost:8080` for the example service) and check what metrics are exposeed on the metrics endpoint `/metrics`. From there you can query prometheus for them.

#### How to onboard a service to metrics
When creating your service do the following to onboard to metrics:
1. Add an entry in `./prometheus/prometheus.yml` specifying your service:port name as a target (see the `example-service` for example)
2. In the `compose.yaml` file make sure you expose the port on which you'll expose metrics (in case of the example app port 8080)
3. Expose metrics on a `/metrics` endpoint at the port you registered in the `prometheus.yml` (to do this you can follow the example service or google it)

_Note: normally we would push these metrics to some kind of visualization tool like Grafana but for the purpose of this project we'll stick with basic queries via prometheus_

## Order Services
The order system has an order-service that handles incoming order requests and publishes events, and an order-queue-service that manages the queues used for order processing and notifications.

1. `order-service`
   - Accepts client order requests.
   - Publishes `<Order Message>` events to RabbitMQ.
   - Exposes:
     - `GET /healthz`
     - `GET /metrics`
     - `POST /orders`
2. `order-queue-service`
   - Declares and monitors the queue topology used by the order flow.
   - Manages:
     - `order.queue`
     - `order.dlq`
     - `order-result-notification.queue`
   - Exposes:
     - `GET /healthz`
     - `GET /metrics`
     - `GET /queues`


