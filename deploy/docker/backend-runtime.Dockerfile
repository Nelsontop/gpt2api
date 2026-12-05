FROM curlimages/curl

USER root

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app

COPY bin/docker/api /app/api
COPY bin/docker/admin /app/admin
COPY bin/docker/openai /app/openai
COPY bin/docker/worker /app/worker
COPY configs /app/configs

ENV TZ=Asia/Shanghai
USER 0:0

EXPOSE 17180 17188 17200
ENTRYPOINT ["/app/api"]