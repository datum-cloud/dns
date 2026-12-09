---- MODULE MCZoneClaims ----
\* Three projects: one zone for x.example and two for children of it.
EXTENDS ZoneClaims
MCName == [z \in Z |-> IF z = "b" THEN "x" ELSE IF z = "a" THEN "ax" ELSE "bx"]
MCCovers(p, c) == p = "x" /\ c \in {"ax", "bx"}
====
