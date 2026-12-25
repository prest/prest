COPY (SELECT g FROM generate_series(1, 200000) g) TO STDOUT
