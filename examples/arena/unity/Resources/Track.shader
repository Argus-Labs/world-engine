Shader "World/Track" {
    Properties { _Color ("Color", Color) = (1,1,1,1) }
    SubShader {
        Pass {
            CGPROGRAM
            #pragma vertex vert
            #pragma fragment frag
            #include "UnityCG.cginc"
            struct Vertex { float4 position : SV_POSITION; float shade : TEXCOORD0; };
            Vertex vert(float4 position : POSITION, float3 normal : NORMAL) {
                Vertex result;
                result.position = UnityObjectToClipPos(position);
                result.shade = .72 + dot(UnityObjectToWorldNormal(normal), float3(-.2, .36, -.12));
                return result;
            }
            fixed4 _Color;
            fixed4 frag(Vertex v) : SV_Target { return fixed4(_Color.rgb * v.shade, 1); }
            ENDCG
        }
    }
}
