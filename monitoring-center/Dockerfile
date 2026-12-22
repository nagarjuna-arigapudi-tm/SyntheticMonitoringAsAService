# Monitoring-center worker with Playwright browsers. Keep the base image tag in
# step with the playwright version in package.json.
FROM mcr.microsoft.com/playwright:v1.49.0-noble
WORKDIR /app
ENV NODE_ENV=production
COPY package.json package-lock.json* ./
RUN npm install --omit=dev --no-audit --no-fund
COPY src ./src
# OpenShift runs with an arbitrary UID in group 0. Plain Kubernetes (EKS, GKE,
# AKS) needs a numeric USER so runAsNonRoot can be verified: uid 10001.
RUN useradd --uid 10001 --gid 0 --create-home --home-dir /home/synmon synmon \
 && chgrp -R 0 /app && chmod -R g=u /app
ENV HOME=/home/synmon
USER 10001
EXPOSE 9090
HEALTHCHECK --interval=30s --timeout=3s CMD node -e "fetch('http://127.0.0.1:9090/healthz').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"
CMD ["node", "src/index.js"]
