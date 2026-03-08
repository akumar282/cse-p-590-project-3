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
