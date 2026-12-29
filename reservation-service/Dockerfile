FROM python:3.12-alpine
WORKDIR /service
COPY service.py /service/service.py
RUN adduser -D -u 10001 adapter && mkdir /data && chown adapter /data
USER 10001
ENV PARKING_DB=/data/state.sqlite3
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["python3", "-B", "/service/service.py"]
