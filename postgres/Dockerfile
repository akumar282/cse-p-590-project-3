FROM postgres:16

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        postgresql-16-pgtap \
        libtap-parser-sourcehandler-pgtap-perl \
    && rm -rf /var/lib/apt/lists/*

COPY db/init.sh /docker-entrypoint-initdb.d/init.sh
RUN sed -i 's/\r//' /docker-entrypoint-initdb.d/init.sh \
    && chmod +x /docker-entrypoint-initdb.d/init.sh
