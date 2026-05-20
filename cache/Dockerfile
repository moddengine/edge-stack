FROM nginx:1.31.0
COPY nginx.conf /etc/nginx/nginx.conf
CMD ["sh", "-c", "rm -f /var/socket/image-cache.sock && exec nginx -g 'daemon off;'"]
