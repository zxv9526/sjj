package com.familynas.agent;
import android.app.Activity; import android.os.Bundle; import android.widget.TextView;
public class MainActivity extends Activity {
  protected void onCreate(Bundle b){ super.onCreate(b);
    TextView t=new TextView(this); t.setTextSize(20); t.setPadding(48,48,48,48);
    t.setText("家庭 NAS 助手\n\n请把客服给你的配对码发给客服，等待远程检测。");
    setContentView(t); }
}
