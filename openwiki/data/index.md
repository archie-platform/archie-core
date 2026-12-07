# Files

- [PostgreSQL, migrations and sealed secrets](postgres.md) - How the binary opens its one Postgres pool, applies one ordered migration series as the owner role under an advisory lock and grants the runtime role DML only, why the deletion record lives outside the database, and how credentials are sealed at rest.
