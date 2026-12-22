FROM python:3.12-slim

WORKDIR /work
COPY requirements.txt requirements-ext.txt ./
RUN pip install --no-cache-dir -r requirements.txt
# A later release beside it, for the scripts that put this path first.
RUN pip install --no-cache-dir --target /opt/zenoh-ext -r requirements-ext.txt

CMD ["sleep", "infinity"]
