// pgJDBC through the walpin proxy. Each check opens its own connections, so one
// failure does not hide the next.
import java.io.*;
import java.sql.*;
import java.util.*;
import java.util.concurrent.*;
import org.postgresql.PGConnection;

public class DriverTest {
    static final String URL = "jdbc:postgresql://127.0.0.1:6432/acme?user=postgres&sslmode=disable";
    static int failed;

    interface Check { void run() throws Exception; }

    static void check(String name, Check c) {
        try {
            c.run();
            System.out.println("ok    " + name);
        } catch (Throwable e) {
            failed++;
            System.out.println("FAIL  " + name + ": " + String.valueOf(e.getMessage()).replace('\n', ' '));
        }
    }

    static Connection open(String extra) throws SQLException {
        return DriverManager.getConnection(URL + extra);
    }

    static void expect(Object got, Object want) {
        if (!Objects.equals(got, want)) throw new AssertionError("got " + got + ", want " + want);
    }

    static String one(Connection c, String sql) throws SQLException {
        try (Statement s = c.createStatement(); ResultSet r = s.executeQuery(sql)) {
            return r.next() ? r.getString(1) : null;
        }
    }

    static void put(PreparedStatement p, String k, int v) throws SQLException {
        p.setString(1, k);
        p.setInt(2, v);
        p.executeUpdate();
    }

    static final String UPSERT =
        "INSERT INTO items (tenant, k, v) VALUES ('acme', ?, ?) ON CONFLICT (tenant, k) DO UPDATE SET v = excluded.v";

    // Repeats one statement well past prepareThreshold, with pauses that let
    // the pin go and the ramp move, so both clusters are used.
    static void repeated(String extra) throws Exception {
        try (Connection c = open(extra);
             PreparedStatement w = c.prepareStatement(UPSERT);
             PreparedStatement r = c.prepareStatement("SELECT v, host(inet_server_addr()) FROM items WHERE k = ?")) {
            Set<String> servers = new HashSet<>();
            for (int i = 0; i < 80; i++) {
                put(w, "repeat" + extra, i);
                r.setString(1, "repeat" + extra);
                try (ResultSet rs = r.executeQuery()) {
                    rs.next();
                    expect(rs.getInt(1), i);
                    servers.add(rs.getString(2));
                }
                if (i % 10 == 9) Thread.sleep(1500);
            }
            expect(servers.size(), 2);
        }
    }

    public static void main(String[] args) throws Exception {
        check("connect and driver metadata", () -> {
            try (Connection c = open("")) {
                // The driver must report the server's own major version, whichever one the clusters run.
                try (Statement q = c.createStatement(); ResultSet v = q.executeQuery("SHOW server_version_num")) {
                    v.next();
                    expect(c.getMetaData().getDatabaseMajorVersion(), Integer.parseInt(v.getString(1)) / 10000);
                }
                try (ResultSet t = c.getMetaData().getColumns(null, "public", "items", null)) {
                    int n = 0;
                    while (t.next()) n++;
                    expect(n, 4);
                }
            }
        });
        check("server-side prepared statements across a moving tenant", () -> repeated(""));
        check("the same, prepared at once with binary transfer", () -> repeated("&prepareThreshold=-1"));
        check("the same, simple query protocol", () -> repeated("&preferQueryMode=simple"));
        check("batch insert and generated keys", () -> {
            for (String extra : new String[] {"", "&reWriteBatchedInserts=true"}) {
                try (Connection c = open(extra);
                     PreparedStatement p = c.prepareStatement(UPSERT, new String[] {"id"})) {
                    for (int i = 0; i < 200; i++) {
                        p.setString(1, "batch" + i);
                        p.setInt(2, i);
                        p.addBatch();
                    }
                    expect(p.executeBatch().length, 200);
                    try (ResultSet k = p.getGeneratedKeys()) {
                        int n = 0;
                        while (k.next()) n++;
                        expect(n, 200);
                    }
                }
            }
        });
        check("transaction commit, rollback and savepoint", () -> {
            try (Connection c = open(""); PreparedStatement p = c.prepareStatement(UPSERT)) {
                c.setAutoCommit(false);
                put(p, "tx", 1);
                c.commit();
                put(p, "tx", 2);
                c.rollback();
                put(p, "tx", 3);
                Savepoint s = c.setSavepoint();
                put(p, "tx", 4);
                c.rollback(s);
                c.commit();
                c.setAutoCommit(true);
                expect(one(c, "SELECT v FROM items WHERE k = 'tx'"), "3");
            }
        });
        check("error in a transaction, then the connection is reused", () -> {
            try (Connection c = open("")) {
                c.setAutoCommit(false);
                try {
                    one(c, "SELECT 1/0");
                    throw new AssertionError("no error");
                } catch (SQLException e) {
                    expect(e.getSQLState(), "22012");
                }
                c.rollback();
                expect(one(c, "SELECT 1"), "1");
                c.commit();
            }
        });
        check("cursor fetching with a fetch size", () -> {
            try (Connection c = open("")) {
                c.setAutoCommit(false);
                try (Statement s = c.createStatement()) {
                    s.setFetchSize(50);
                    try (ResultSet r = s.executeQuery("SELECT generate_series(1, 5000)")) {
                        int n = 0;
                        while (r.next()) n++;
                        expect(n, 5000);
                    }
                }
                c.commit();
            }
        });
        check("COPY in and out", () -> {
            try (Connection c = open("")) {
                var copy = c.unwrap(PGConnection.class).getCopyAPI();
                StringBuilder in = new StringBuilder();
                for (int i = 0; i < 1000; i++) in.append("acme,copy").append(i).append(',').append(i).append('\n');
                expect(copy.copyIn("COPY items (tenant, k, v) FROM STDIN (FORMAT csv)", new StringReader(in.toString())), 1000L);
                StringWriter out = new StringWriter();
                expect(copy.copyOut("COPY (SELECT k FROM items WHERE k LIKE 'copy%') TO STDOUT", out), 1000L);
            }
        });
        check("query timeout cancels, then the connection works", () -> {
            try (Connection c = open(""); Statement s = c.createStatement()) {
                s.setQueryTimeout(1);
                long start = System.nanoTime();
                try {
                    s.execute("SELECT pg_sleep(20)");
                    throw new AssertionError("not cancelled");
                } catch (SQLException e) {
                    expect(e.getSQLState(), "57014");
                }
                if (System.nanoTime() - start > 10e9) throw new AssertionError("cancel took too long");
                expect(one(c, "SELECT 1"), "1");
            }
        });
        check("eight connections, each reading its own writes", () -> {
            ExecutorService pool = Executors.newFixedThreadPool(8);
            try {
                List<Future<Void>> all = new ArrayList<>();
                for (int t = 0; t < 8; t++) {
                    String key = "thread" + t;
                    all.add(pool.submit(() -> {
                        try (Connection c = open("");
                             PreparedStatement w = c.prepareStatement(UPSERT);
                             PreparedStatement r = c.prepareStatement("SELECT v FROM items WHERE k = ?")) {
                            for (int i = 0; i < 150; i++) {
                                put(w, key, i);
                                r.setString(1, key);
                                try (ResultSet rs = r.executeQuery()) {
                                    rs.next();
                                    expect(rs.getInt(1), i);
                                }
                                if (i % 30 == 29) Thread.sleep(1000);
                            }
                        }
                        return null;
                    }));
                }
                for (Future<Void> f : all) f.get(120, TimeUnit.SECONDS);
            } finally {
                pool.shutdownNow();
            }
        });

        check("settings made inside a transaction apply to it", () -> {
            try (Connection c = open(""); Statement s = c.createStatement()) {
                c.setAutoCommit(false);
                s.execute("SET TRANSACTION ISOLATION LEVEL SERIALIZABLE");
                s.execute("SET LOCAL search_path = pg_catalog");
                s.execute("SET LOCAL statement_timeout = 1234");
                expect(one(c, "SHOW transaction_isolation"), "serializable");
                expect(one(c, "SHOW search_path"), "pg_catalog");
                expect(one(c, "SHOW statement_timeout"), "1234ms");
                c.commit();
            }
        });

        // Settings sent at login, and settings changed later, are applied to
        // every transaction, as well as the one that follows.
        check("currentSchema and options apply inside transactions", () -> {
            try (Connection c = open("&currentSchema=pg_catalog&options=-c%20statement_timeout=1234%20-c%20default_transaction_isolation=serializable")) {
                for (int i = 0; i < 3; i++) {
                    c.setAutoCommit(false);
                    expect(one(c, "SHOW transaction_isolation"), "serializable");
                    expect(one(c, "SHOW search_path"), "pg_catalog");
                    expect(one(c, "SHOW statement_timeout"), "1234ms");
                    c.commit();
                }
            }
        });
        check("setTransactionIsolation(SERIALIZABLE) applies to later transactions", () -> {
            try (Connection c = open("")) {
                c.setTransactionIsolation(Connection.TRANSACTION_SERIALIZABLE);
                c.setAutoCommit(false);
                expect(one(c, "SHOW transaction_isolation"), "serializable");
                c.commit();
                expect(one(c, "SHOW transaction_isolation"), "serializable");
                c.commit();
            }
        });
        check("setSchema applies to later statements", () -> {
            try (Connection c = open("")) {
                c.setSchema("pg_catalog");
                expect(one(c, "SHOW search_path"), "pg_catalog");
            }
        });
        check("settings the proxy cannot apply are refused at login", () -> {
            try (Connection c = open("&options=-c%20work_mem=1MB")) {
                throw new AssertionError("work_mem was accepted");
            } catch (SQLException e) {
                expect(e.getSQLState(), "0A000");
                if (!e.getMessage().contains("options")) throw new AssertionError(e.getMessage());
            }
        });
        check("an application name and another time zone are accepted", () -> {
            java.util.TimeZone before = java.util.TimeZone.getDefault();
            java.util.TimeZone.setDefault(java.util.TimeZone.getTimeZone("Europe/Warsaw"));
            try (Connection c = open("&ApplicationName=jdbctest")) {
                expect(one(c, "SELECT 1"), "1");
            } finally {
                java.util.TimeZone.setDefault(before);
            }
        });

        System.out.println(failed == 0 ? "all checks passed" : failed + " checks failed");
        System.exit(failed == 0 ? 0 : 1);
    }
}
