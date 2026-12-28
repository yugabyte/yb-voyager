# Test-only image: PostgreSQL 19 that passes voyager's YugabyteDB AMP identity check. See yb_amp_test_marker.c.
FROM docker.io/library/postgres:19 AS build
RUN apt-get update \
	&& apt-get install -y --no-install-recommends build-essential postgresql-server-dev-19 \
	&& rm -rf /var/lib/apt/lists/*
COPY yb_amp_test_marker.c Makefile /build/
RUN make -C /build && make -C /build install

FROM docker.io/library/postgres:19
COPY --from=build /usr/lib/postgresql/19/lib/yb_amp_test_marker.so /usr/lib/postgresql/19/lib/
