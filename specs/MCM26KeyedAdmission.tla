---------------------- MODULE MCM26KeyedAdmission ----------------------
(* Model instance for M26KeyedAdmission: three keyed requests and one keyed  *)
(* schedule fire race for ONE business key, each proposing a distinct run id; *)
(* one older-binary plain enqueue (o1) writes unrelated unkeyed work.         *)
EXTENDS M26KeyedAdmission, TLC
CONSTANTS r1, r2, r3, f1, o1, i1, i2, i3, i4, i5
MCRequests == {r1, r2, r3}
MCFires == {f1}
MCOlds == {o1}
MCProp == (r1 :> i1) @@ (r2 :> i2) @@ (r3 :> i3) @@ (f1 :> i4) @@ (o1 :> i5)
=============================================================================
