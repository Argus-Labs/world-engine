Shader "WorldSample/Column"
{
    Properties { _Color ("Color", Color) = (1, 1, 1, 1) }
    SubShader
    {
        Pass
        {
            CGPROGRAM
            #pragma vertex vert
            #pragma fragment frag
            #include "UnityCG.cginc"

            struct Vertex {
                float4 position : SV_POSITION;
                float shade : TEXCOORD0;
            };

            Vertex vert(float4 position : POSITION, float3 normal : NORMAL)
            {
                Vertex result;
                result.position = UnityObjectToClipPos(position);
                float3 n = UnityObjectToWorldNormal(normal);
                result.shade = 0.78 + n.y * 0.22 - n.x * 0.26;
                return result;
            }

            fixed4 _Color;
            fixed4 frag(Vertex input) : SV_Target
            {
                return fixed4(_Color.rgb * input.shade, 1);
            }
            ENDCG
        }
    }
}
