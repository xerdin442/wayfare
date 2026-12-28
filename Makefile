PROTO_DIR := proto
PROTO_SRC := $(wildcard $(PROTO_DIR)/*.proto)
GO_OUT := shared/pkg

.PHONY: compile-proto
compile-proto:
	protoc \
		-I=$(PROTO_DIR) \
		--go_out=$(GO_OUT) \
		--go_opt=paths=source_relative \
		--go-grpc_out=$(GO_OUT) \
		--go-grpc_opt=paths=source_relative \
		$(PROTO_SRC)

.PHONY: e2e
e2e:
	go test -tags e2e -count=1 -v -timeout 20m ./tests/e2e

# The same MongoDB version as the stack, on a free port, without a data volume
.PHONY: integration
integration: MONGO_IMAGE = $(shell sed -n 's/^ *image: *\(mongo:[^ ]*\) *$$/\1/p' docker-compose.yml)
integration:
	@set -e; \
	id=$$(docker run --detach --publish 127.0.0.1::27017 --tmpfs /data/db --tmpfs /data/configdb $(MONGO_IMAGE)); \
	trap 'docker rm --force --volumes $$id > /dev/null' EXIT; \
	trap 'exit 1' INT TERM; \
	TEST_MONGO_URI="mongodb://$$(docker port $$id 27017)" \
		go test -tags integration -count=1 ./shared/models ./services/.../repository
