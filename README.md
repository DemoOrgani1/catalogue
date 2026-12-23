[![Build Status](https://travis-ci.org/microservices-demo/catalogue.svg?branch=master)](https://travis-ci.org/microservices-demo/catalogue) 
[![Coverage Status](https://coveralls.io/repos/github/microservices-demo/catalogue/badge.svg?branch=master)](https://coveralls.io/github/microservices-demo/catalogue?branch=master)
[![Go Report Card](https://goreportcard.com/badge/github.com/microservices-demo/catalogue)](https://goreportcard.com/report/github.com/microservices-demo/catalogue)
[![Microbadger](https://images.microbadger.com/badges/image/weaveworksdemos/catalogue.svg)](http://microbadger.com/images/weaveworksdemos/catalogue "Get your own image badge on microbadger.com")


# DEPRECATED: Catalogue
A microservices-demo service that provides catalogue/product information. 
This service is built, tested and released by travis.

## Bugs, Feature Requests and Contributing
We'd love to see community contributions. We like to keep it simple and use Github issues to track bugs and feature requests and pull requests to manage contributions.


### API Spec

Checkout the API Spec [here](http://microservices-demo.github.io/api/index?url=https://raw.githubusercontent.com/microservices-demo/catalogue/master/api-spec/catalogue.json)


### To build this service

#### Dependencies
```
go get -u github.com/FiloSottile/gvt
gvt restore
```

#### Go tools
In order to build the project locally you need to make sure that the repository directory is located in the correct
$GOPATH directory: $GOPATH/src/github.com/microservices-demo/catalogue/. Once that is in place you can build by running:

```
cd $GOPATH/src/github.com/microservices-demo/catalogue/cmd/cataloguesvc/
go build -o catalogue
```

The result is a binary named `catalogue`, in the current directory.

#### Docker
`docker-compose build`

### To run the service on port 8080

#### Go native

If you followed to Go build instructions, you should have a "catalogue" binary in $GOPATH/src/github.com/microservices-demo/catalogue/cmd/cataloguesvc/.
To run it use:
```
./catalogue
```

#### Docker
`docker-compose up`

### Run tests before submitting PRs
`make test`

### Check whether the service is alive
`curl http://localhost:8080/health`

### Use the service endpoints
`curl http://localhost:8080/catalogue`

### Stock (internal, used by orders)
The `count` of each sock is its stock. Orders reserve stock when an order is placed and release it when the
order fails or is cancelled. Both calls are all-or-nothing (one transaction) and quantities for the same sock
are added together. These endpoints are not proxied by the front-end.

```
curl -XPOST http://localhost:8080/stock/reserve -d '{"items":[{"id":"03fef6ac-1896-4ce8-bd69-b798f85c6e0b","quantity":1}]}'
# 200 {"status":"ok"}
# 409 {"error":"out of stock","items":[{"id":...,"name":"Holy","requested":2,"available":1}],...}  nothing reserved
# 400 invalid request (empty, missing id, quantity < 1)   404 unknown sock
curl -XPOST http://localhost:8080/stock/release -d '{"items":[{"id":"03fef6ac-1896-4ce8-bd69-b798f85c6e0b","quantity":1}]}'
```

Orders send a `reservationId` (1–64 letters, digits or `-`) with both calls, which makes them safe to retry:

```
curl -XPOST http://localhost:8080/stock/reserve -d '{"reservationId":"6b29…","items":[{"id":"03fef6ac-1896-4ce8-bd69-b798f85c6e0b","quantity":1}]}'
# reserving an id that was already reserved: 200, stock is not taken again
curl -XPOST http://localhost:8080/stock/release -d '{"reservationId":"6b29…"}'
# puts back exactly what that reservation took, once; an unknown or already released id: 200, nothing changes
```

Keyed reservations are kept in the `stock_reservation` table (created automatically on first use), in the same
transaction as the stock change. Calls without a `reservationId` keep the item-based behaviour above.

### Push the service to Docker Container Registry
`GROUP=weaveworksdemos COMMIT=test ./scripts/push.sh`

## Test Zipkin

To test with Zipkin

```
docker-compose -f docker-compose-zipkin.yml build
docker-compose -f docker-compose-zipkin.yml up
```
It takes about 10 seconds to seed data

you should see it at:
[http://localhost:9411/](http://localhost:9411)

be sure to hit the "Find Traces" button.  You may need to reload the page.

when done you can run:
```
docker-compose -f docker-compose-zipkin.yml down
```
