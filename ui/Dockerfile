FROM docker.io/library/node:22-alpine AS build
WORKDIR /ui
COPY package.json package-lock.json* ./
RUN npm install --no-audit --no-fund
COPY . .
RUN npm run build

FROM docker.io/nginxinc/nginx-unprivileged:1.27-alpine
COPY --from=build /ui/dist /usr/share/nginx/html
COPY nginx.conf.template /etc/nginx/templates/default.conf.template
ENV API_URL=http://synmon-api:8080 SECRETS_URL=http://synmon-secrets:8080 COST_URL=http://synmon-cost:8080 OIDC_CONNECT_SRC=""
EXPOSE 8080
